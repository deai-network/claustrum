package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func codeOf(err error) string {
	var f *failure
	if errors.As(err, &f) {
		return f.Code
	}
	return fmt.Sprintf("not a failure: %v", err)
}

func TestFramesCutOffOrTooLongAreBadInput(t *testing.T) {
	var buf bytes.Buffer
	if err := writeFrame(&buf, 'H', []byte("abc")); err != nil {
		t.Fatal(err)
	}
	whole := buf.String()
	if whole != "H\x00\x00\x00\x03abc" {
		t.Fatalf("frame %q", whole)
	}
	typ, p, err := readFrame(strings.NewReader(whole))
	if err != nil || typ != 'H' || string(p) != "abc" {
		t.Fatal(typ, p, err)
	}
	if _, _, err := readFrame(strings.NewReader("")); err != io.EOF {
		t.Fatalf("a clean end: %v", err)
	}
	for _, cut := range []int{1, 4, 5, 7} {
		if _, _, err := readFrame(strings.NewReader(whole[:cut])); codeOf(err) != "bad-input" {
			t.Errorf("cut at %d: %v", cut, err)
		}
	}
	if _, _, err := readFrame(strings.NewReader("G\x00\x10\x00\x01")); codeOf(err) != "bad-input" {
		t.Errorf("too long: %v", err)
	}
	if err := writeFrame(io.Discard, 'G', make([]byte, maxFrame+1)); err == nil {
		t.Error("a frame too long was written")
	}
	if err := writeFrame(io.Discard, 'G', make([]byte, maxFrame)); err != nil {
		t.Error(err)
	}
}

func TestHeadKnowsNullFromZero(t *testing.T) {
	parse := func(change func(h map[string]any)) Head {
		t.Helper()
		m := testHead()
		change(m)
		h, err := newEngine(&newInput().head(m).Buffer).head("lay", false)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	h := parse(func(map[string]any) {})
	if h.Limit != -1 || h.Most != -1 || h.Living != nil || h.allowed() != -1 {
		t.Errorf("null: %d %d %v %d", h.Limit, h.Most, h.Living, h.allowed())
	}
	if h.Agent != testAgent || !bytes.Equal(h.Key, testKey) || h.Size != 1000 || h.Free != 0 {
		t.Errorf("head %v", h)
	}
	h = parse(func(m map[string]any) { m["limit"], m["most"], m["living"] = 0, 0, []string{} })
	if h.Limit != 0 || h.Most != 0 || h.Living == nil || len(h.Living) != 0 || h.allowed() != 0 {
		t.Errorf("zero: %d %d %#v %d", h.Limit, h.Most, h.Living, h.allowed())
	}
	for _, c := range []struct{ limit, most, want any }{{10, nil, 10}, {nil, 7, 7}, {10, 7, 7}, {7, 10, 7}} {
		h = parse(func(m map[string]any) { m["limit"], m["most"] = c.limit, c.most })
		if h.allowed() != int64(c.want.(int)) {
			t.Errorf("%v: %d", c, h.allowed())
		}
	}
	// missing is as null; a free that isn't told is 2 GB
	h = parse(func(m map[string]any) { delete(m, "limit"); delete(m, "free"); delete(m, "living") })
	if h.Limit != -1 || h.Free != 2<<30 || h.Living != nil {
		t.Errorf("missing: %d %d %v", h.Limit, h.Free, h.Living)
	}
	many := make([]string, 4001)
	for i := range many {
		many[i] = testAgent
	}
	if h = parse(func(m map[string]any) { m["living"] = many[:4000] }); len(h.Living) != 4000 {
		t.Errorf("4000 living: %d", len(h.Living))
	}
	if h = parse(func(m map[string]any) { m["living"] = many }); h.Living != nil {
		t.Errorf("more than 4000 living: %d", len(h.Living))
	}
}

func TestHeadOfParts(t *testing.T) {
	m := testHead()
	m["parts"] = []any{map[string]any{"at": ""}, map[string]any{"at": "members/b"}, map[string]any{"at": nil}}
	h, err := newEngine(&newInput().head(m).Buffer).head("fill", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Parts) != 3 || *h.Parts[0].At != "." || *h.Parts[1].At != "members/b" || h.Parts[2].At != nil {
		t.Errorf("parts %+v", h.Parts)
	}
	for _, at := range []string{"/etc", "..", "a/../..", "a/..", "a\x00b"} {
		m["parts"] = []any{map[string]any{"at": at}}
		if _, err := newEngine(&newInput().head(m).Buffer).head("fill", false); codeOf(err) != "bad-input" {
			t.Errorf("at %q: %v", at, err)
		}
	}
}

func TestHeadThatIsWrongIsBadInput(t *testing.T) {
	bad := map[string]func(map[string]any){
		"version":   func(m map[string]any) { m["v"] = 2 },
		"no agent":  func(m map[string]any) { delete(m, "agent") },
		"agent":     func(m map[string]any) { m["agent"] = "../x" },
		"no key":    func(m map[string]any) { delete(m, "key") },
		"short key": func(m map[string]any) { m["key"] = []byte("short") },
		"no size":   func(m map[string]any) { delete(m, "size") },
		"limit":     func(m map[string]any) { m["limit"] = -5 },
		"living":    func(m map[string]any) { m["living"] = []string{"x"} },
		"no parts":  func(map[string]any) {},
	}
	for name, change := range bad {
		m := testHead()
		change(m)
		cmd := "lay"
		if name == "no parts" {
			cmd = "fill"
		}
		if _, err := newEngine(&newInput().head(m).Buffer).head(cmd, false); codeOf(err) != "bad-input" {
			t.Errorf("%s: %v", name, err)
		}
	}
	// a first frame that isn't a head, and none at all
	for _, in := range []*input{newInput().frame('G', nil), newInput(), newInput().frame('H', []byte("no"))} {
		if _, err := newEngine(&in.Buffer).head("lay", false); codeOf(err) != "bad-input" {
			t.Errorf("%q: %v", in.String(), err)
		}
	}
}

func TestHeadThroughTheDoorHasNoKey(t *testing.T) {
	m := map[string]any{"v": 1, "token": "tok", "parts": []any{}}
	h, err := newEngine(&newInput().head(m).Buffer).head("lay", true)
	if err != nil || h.Token != "tok" || h.Key != nil {
		t.Fatal(h, err)
	}
	m["key"] = testKey
	if _, err := newEngine(&newInput().head(m).Buffer).head("lay", true); codeOf(err) != "bad-input" {
		t.Error("a key through the door:", err)
	}
	delete(m, "key")
	delete(m, "token")
	if _, err := newEngine(&newInput().head(m).Buffer).head("lay", true); codeOf(err) != "bad-input" {
		t.Error("no token:", err)
	}
}

func TestKeyInATrimIsBadInput(t *testing.T) {
	m := map[string]any{"v": 1, "limit": 100, "most": nil, "free": 0, "need": 5, "for": "/x", "living": nil}
	h, err := newEngine(&newInput().head(m).Buffer).head("trim", false)
	if err != nil || h.Limit != 100 || h.Need != 5 || h.For != "/x" || h.Agent != "" {
		t.Fatal(h, err)
	}
	for _, key := range []any{testKey, "", nil} {
		m["key"] = key
		if _, err := newEngine(&newInput().head(m).Buffer).head("trim", false); codeOf(err) != "bad-input" {
			t.Errorf("key %v: %v", key, err)
		}
		code, out, _ := runCmd(&newInput().head(m).Buffer, "trim", "--cache", testCacheDir(t))
		if code != exitGivenUp || !strings.Contains(out, `"code":"bad-input"`) {
			t.Errorf("key %v: exit %d, %q", key, code, out)
		}
	}
}

func TestSilenceFromTheEngineIsBrokenOff(t *testing.T) {
	old := silence
	silence = 300 * time.Millisecond
	t.Cleanup(func() { silence = old })

	// nothing at all
	r, w := io.Pipe()
	defer w.Close()
	start := time.Now()
	if _, err := newEngine(r).head("lay", false); codeOf(err) != "broken-off" {
		t.Fatal(err)
	}
	if d := time.Since(start); d < silence || d > 10*silence {
		t.Error("gave up after", d)
	}

	// empty G frames count as life, and so does a byte of a long frame; a wait
	// that isn't on the engine isn't counted
	r, w = io.Pipe()
	defer w.Close()
	e := newEngine(r)
	go func() {
		head := newInput().head(testHead()).Bytes()
		w.Write(head)
		for range 6 {
			time.Sleep(silence / 3)
			writeFrame(w, frameGiven, nil)
		}
		for _, b := range []byte("G\x00\x00\x00\x02ab") {
			time.Sleep(silence / 3)
			w.Write([]byte{b})
		}
		writeFrame(w, frameGivenEnd, nil)
	}()
	if _, err := e.head("lay", false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * silence)
	got, err := io.ReadAll(e.given(nobody))
	if err != nil || string(got) != "ab" {
		t.Fatalf("%q %v", got, err)
	}
	// and then nothing more
	if _, err := io.ReadAll(e.given(nobody)); codeOf(err) != "broken-off" {
		t.Fatal(err)
	}
}

func TestGivenIsReadUpToItsEndEachTime(t *testing.T) {
	in := newInput().given([]byte("first")).frame(frameGiven, nil).given([]byte("second"))
	e := newEngine(&in.Buffer)
	for _, want := range []string{"first", "second"} {
		got, err := io.ReadAll(e.given(nobody))
		if err != nil || string(got) != want {
			t.Fatalf("%q %v", got, err)
		}
	}
	if _, err := io.ReadAll(e.given(nobody)); codeOf(err) != "bad-input" {
		t.Error("an end without g:", err)
	}
	if err := e.untilClosed(); err != nil {
		t.Error(err)
	}
}

func TestLines(t *testing.T) {
	old := lineEvery
	lineEvery = time.Hour
	t.Cleanup(func() { lineEvery = old })
	var b bytes.Buffer
	l := newLines(&b)
	l.want([]int{0, 1, 2, 5, 7, 8})
	l.at(3) // too soon after the last line
	l.want(nil)
	lineEvery = 0
	l.at(12)
	l.end(layEnd{CacheBytes: 1, ServerBytes: 2, Thrown: 3, Use: Use{Used: 4, Agents: 5, Why: "no-room"}})
	l.want([]int{1})
	l.at(13)
	l.failed(noCache("busy", "x"))
	want := `{"want":"0-2,5,7-8"}
{"want":""}
{"at":12}
{"end":{"cache_bytes":1,"server_bytes":2,"thrown":3,"used":4,"agents":5,"kept":false,"why":"no-room"}}
`
	if b.String() != want {
		t.Errorf("lines:\n%s", b.String())
	}
	b.Reset()
	l = newLines(&b)
	l.failed(noCache("busy", "x"))
	l.end(fillEnd{})
	if b.String() != `{"failed":{"code":"busy","text":"x"}}`+"\n" {
		t.Errorf("failed: %s", b.String())
	}
	e, _ := json.Marshal(fillEnd{ReadBytes: 9, Use: Use{Kept: true}})
	if string(e) != `{"read_bytes":9,"thrown":0,"used":0,"agents":0,"kept":true,"why":""}` {
		t.Errorf("fill's end: %s", e)
	}
	// a head doesn't print its key
	h := Head{Agent: testAgent, Key: testKey, Token: "tok-secret"}
	for _, s := range []string{fmt.Sprint(h), fmt.Sprintf("%+v %#v %x", h, &h, h)} {
		if strings.Contains(s, "0123456789abcdef") || strings.Contains(s, "48 49") || strings.Contains(s, "30313233") || strings.Contains(s, "tok-secret") {
			t.Errorf("printed: %s", s)
		}
	}
}

// The token of the door is the engine's side's: "keep" is told it, and answers
// only that it is ready.
func TestKeepHasItsToken(t *testing.T) {
	m := testHead()
	if _, err := newEngine(&newInput().head(m).Buffer).head("keep", false); codeOf(err) != "bad-input" {
		t.Error("without a token:", err)
	}
	m["token"] = "tok"
	h, err := newEngine(&newInput().head(m).Buffer).head("keep", false)
	if err != nil || h.Token != "tok" || !bytes.Equal(h.Key, testKey) {
		t.Fatal(h, err)
	}
	var b bytes.Buffer
	if err := newLines(&b).ready(); err != nil || b.String() != "{\"ready\":true}\n" {
		t.Errorf("%q %v", b.String(), err)
	}
}

func TestHeadWithoutSpareOwnSparesIt(t *testing.T) {
	for _, cmd := range []string{"lay", "fill", "keep", "trim"} {
		m := testHead()
		m["token"], m["parts"] = "tok", []any{}
		if cmd == "trim" {
			delete(m, "key")
		}
		for _, c := range []struct {
			told any // nil: left out
			want bool
		}{{nil, true}, {false, false}, {true, true}} {
			if delete(m, "spare_own"); c.told != nil {
				m["spare_own"] = c.told
			}
			h, err := newEngine(&newInput().head(m).Buffer).head(cmd, false)
			if err != nil || h.SpareOwn != c.want {
				t.Errorf("%s, told %v: %v %v", cmd, c.told, h.SpareOwn, err)
			}
		}
	}
}

func TestAFrameWithItsOwnSmallLimit(t *testing.T) {
	var buf bytes.Buffer
	writeFrame(&buf, doorToken, make([]byte, maxTokenFrame))
	if typ, p, err := readFrameMax(&buf, maxTokenFrame); err != nil || typ != doorToken || len(p) != maxTokenFrame {
		t.Fatal(typ, len(p), err)
	}
	writeFrame(&buf, doorToken, make([]byte, maxTokenFrame+1))
	if _, _, err := readFrameMax(&buf, maxTokenFrame); codeOf(err) != "bad-input" {
		t.Error("too long for the first frame:", err)
	}
}

// JSON can't carry a name that isn't UTF-8: it comes as U+FFFD, which would
// name another folder.
func TestAPathInTheHeadThatIsNotUTF8IsBadInput(t *testing.T) {
	head := `{"v":1,"agent":"` + testAgent + `","size":1,"key":"` + base64.StdEncoding.EncodeToString(testKey) + `",`
	for _, more := range []string{
		`"parts":[{"at":"a\udcffb"}]}`, "\"parts\":[{\"at\":\"a\xffb\"}]}",
		`"parts":[],"for":"/a\udcff"}`, "\"parts\":[],\"for\":\"/a\xff\"}",
	} {
		in := newInput().frame(frameHead, []byte(head+more))
		if _, err := newEngine(&in.Buffer).head("fill", false); codeOf(err) != "bad-input" {
			t.Errorf("%q: %v", more, err)
		}
	}
	in := newInput().frame(frameHead, []byte(head+`"parts":[{"at":"ünï/ő"}],"for":"/é"}`))
	if h, err := newEngine(&in.Buffer).head("fill", false); err != nil || *h.Parts[0].At != "ünï/ő" || h.For != "/é" {
		t.Error(h, err)
	}
}
