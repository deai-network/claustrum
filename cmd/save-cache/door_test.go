package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testToken = "the-token-of-this-session"

// shortDir is a folder with a short path: a socket's path is limited.
func shortDir(t testing.TB) string {
	const base = "/tmp/optio-f17a5f31/t"
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(base, "d")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// useKeepStore makes "keep" use the stores that open gives.
func useKeepStore(t *testing.T, open func(alive func()) (Store, error)) {
	old := keepStore
	keepStore = func(_ string, _ Head, alive func()) (Store, error) { return open(alive) }
	t.Cleanup(func() { keepStore = old })
}

func set[T any](t *testing.T, v *T, to T) {
	old := *v
	*v = to
	t.Cleanup(func() { *v = old })
}

type keeping struct {
	t      *testing.T
	socket string
	stdin  *io.PipeWriter
	lines  *bufio.Reader
	code   chan int
	ended  bool
	last   string // what keep wrote when it ended
}

// startKeep runs "keep" and returns when it has said that it is ready.
func startKeep(t *testing.T, s Store) *keeping {
	useKeepStore(t, func(func()) (Store, error) { return s, nil })
	return runKeeping(t, filepath.Join(shortDir(t), "d"))
}

func runKeeping(t *testing.T, socket string) *keeping {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	k := &keeping{t: t, socket: socket, stdin: inW, lines: bufio.NewReader(outR), code: make(chan int, 1)}
	head := testHead()
	head["token"] = testToken
	cache := testCacheDir(t)
	go func() {
		code := runProgram([]string{"keep", "--cache", cache, "--door", socket}, inR, outW, nil, io.Discard)
		outW.Close()
		k.code <- code
	}()
	inW.Write(newInput().head(head).Bytes())
	t.Cleanup(func() { k.end() })
	if line, err := k.lines.ReadString('\n'); line != `{"ready":true}`+"\n" {
		t.Fatalf("not ready: %q %v", line, err)
	}
	return k
}

// end closes keep's input and waits for it.
func (k *keeping) end() {
	if k.ended {
		return
	}
	k.ended = true
	k.stdin.Close()
	rest := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(k.lines)
		rest <- string(b)
	}()
	select {
	case code := <-k.code:
		if code != 0 {
			k.t.Error("keep ended with", code)
		}
		k.last = <-rest
	case <-time.After(5 * time.Second):
		k.t.Error("keep did not end")
	}
}

func (k *keeping) dial() Store {
	s, err := dialDoor(k.socket, testToken)
	if err != nil {
		k.t.Fatal(err)
	}
	return s
}

// raw is a connection on which a test says what it likes.
func (k *keeping) raw(token string) net.Conn {
	c, err := net.Dial("unix", k.socket)
	if err != nil {
		k.t.Fatal(err)
	}
	k.t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if token != "" {
		send(c, doorToken, []byte(token))
	}
	return c
}

func send(c net.Conn, typ byte, payload []byte) { writeFrame(c, typ, payload) }

func writeHead(sum Sum, size uint64) []byte {
	return binary.BigEndian.AppendUint64(slices.Clone(sum[:]), size)
}

// answerFrame is the next frame that is no sign of life.
func answerFrame(c net.Conn) (typ byte, p []byte, err error) {
	for typ, p, err = readFrame(c); err == nil && typ == doorStill; typ, p, err = readFrame(c) {
	}
	return typ, p, err
}

func wantFrame(t *testing.T, c net.Conn, want byte) []byte {
	t.Helper()
	typ, p, err := answerFrame(c)
	if err != nil || typ != want {
		t.Fatalf("want %q, got %q %v", want, typ, err)
	}
	return p
}

// wantHungUp fails when an answer comes, or when the connection just stays.
func wantHungUp(t *testing.T, c net.Conn, what string) {
	t.Helper()
	r := &lastError{r: c}
	typ, _, err := readFrame(r)
	for err == nil && typ == doorStill {
		typ, _, err = readFrame(r)
	}
	if err == nil {
		t.Fatalf("%s: answered %q", what, typ)
	}
	if errors.Is(r.err, os.ErrDeadlineExceeded) {
		t.Fatalf("%s: not hung up on", what)
	}
}

// lastError keeps the error that readFrame doesn't pass on.
type lastError struct {
	r   io.Reader
	err error
}

func (l *lastError) Read(b []byte) (int, error) {
	n, err := l.r.Read(b)
	l.err = err
	return n, err
}

func TestSameAnswersAsWithoutDoor(t *testing.T) {
	long := strings.Repeat("x", 2*maxFrame+7)
	ask := func(s Store) string {
		var log strings.Builder
		say := func(v ...any) {
			log.WriteString(strings.TrimSpace(strings.ReplaceAll(fmt.Sprintln(v...), long, "LONG")) + "\n")
		}
		lives := 0
		alive := func() { lives++ }
		many := make([]Sum, 20000) // more than one frame of "Q" takes
		many[19999] = sumOf("one")
		have, err := s.Have(many)
		say("have", len(have), slices.Index(have, true), err)
		have, err = s.Have(nil)
		say("none", len(have), err)
		for _, c := range []string{"", "two", long} {
			say("write", s.Write(sumOf(c), int64(len(c)), alive, strings.NewReader(c)))
			var out bytes.Buffer
			err := s.Read(sumOf(c), alive, &out)
			say("read", out.Len(), out.String() == c, err)
		}
		before := lives
		say("wrong", s.Write(sumOf("abc"), 3, alive, strings.NewReader("abd")))
		say("short", s.Write(sumOf("abc"), 3, alive, strings.NewReader("ab")))
		say("over", s.Write(sumOf("abc"), 3, alive, strings.NewReader("abcd")))
		lives = before // the door finds these by itself, without the store
		// one that is too long for that: the store has to find it, and "keep" to say it
		large := strings.Repeat("y", sentWhole+1)
		sum := sumOf(large)
		say("large, wrong", s.Write(sum, int64(len(large)), alive, strings.NewReader(large[1:]+"z")))
		say("large, short", s.Write(sum, int64(len(large)), alive, strings.NewReader(large[1:])))
		say("large, over", s.Write(sum, int64(len(large)), alive, strings.NewReader(large+"y")))
		// which kind of full it is stays with the store: Finish's "why" says it
		say("full", errors.Is(s.Write(sumOf(long+"y"), int64(len(long))+1, alive, strings.NewReader(long+"y")), ErrFull))
		say("gone", s.Read(sumOf("never"), alive, io.Discard))
		say("damaged", s.Read(sumOf("one"), alive, io.Discard))
		keep := append(make([]Sum, 10000), sumOf("two"))
		say("drop", s.Drop(keep, true, alive))
		have, err = s.Have([]Sum{sumOf("two"), sumOf(long)})
		say("after", have, err, "lives", lives)
		use, err := s.Finish(alive)
		say("finish", use, err)
		return log.String()
	}
	prepared := func() *memStore {
		m := newMemStore()
		m.put("one")
		m.damage(sumOf("one"))
		m.limit = 3 * maxFrame
		return m
	}
	direct, behind := prepared(), prepared()
	k := startKeep(t, behind)
	want, got := ask(direct), ask(k.dial())
	if got != want {
		t.Errorf("through the door:\n%s\nwithout it:\n%s", got, want)
	}
	k.end()
	if len(behind.drops) != 1 || len(behind.drops[0]) != 10001 || behind.finished != 1 {
		t.Error(len(behind.drops), behind.finished)
	}
}

func TestWrongTokenIsHungUpOn(t *testing.T) {
	m := newMemStore()
	k := startKeep(t, m)
	for what, send := range map[string]func(net.Conn){
		"wrong":         func(c net.Conn) { send(c, doorToken, []byte(strings.ToUpper(testToken))) },
		"shorter":       func(c net.Conn) { send(c, doorToken, []byte(testToken[1:])) },
		"empty":         func(c net.Conn) { send(c, doorToken, nil) },
		"another frame": func(c net.Conn) { send(c, doorFinish, []byte(testToken)) },
		"no frame":      func(c net.Conn) { c.Write([]byte("GET / HTTP/1.1\r\n\r\n")) },
		"a huge length": func(c net.Conn) { c.Write([]byte{doorToken, 0xff, 0xff, 0xff, 0xff}) },
	} {
		c := k.raw("")
		send(c)
		wantHungUp(t, c, what)
	}
	s, err := dialDoor(k.socket, "not-it")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Have([]Sum{{}}); err == nil {
		t.Error("answered without the token")
	}
	k.end()
	if len(m.reads)+len(m.writes)+len(m.drops) != 0 {
		t.Error("the store was asked")
	}
}

func TestInputClosedEndsIt(t *testing.T) {
	m := newMemStore()
	k := startKeep(t, m)
	in := k.raw(testToken)
	send(in, doorHave, nil)
	wantFrame(t, in, doorHaveAnswer)
	silent := k.raw("")
	waiting := k.raw(testToken) // has the token, the place is taken
	k.end()
	wantHungUp(t, in, "the client in place")
	wantHungUp(t, silent, "the silent one")
	wantHungUp(t, waiting, "the waiting one")
	if _, err := os.Lstat(k.socket); !os.IsNotExist(err) {
		t.Error("the socket stays:", err)
	}
	if m.finished != 1 {
		t.Error("the store was finished", m.finished, "times")
	}
	if k.last != `{"end":{"used":0,"agents":1,"kept":true,"why":""}}`+"\n" {
		t.Errorf("the end line: %q", k.last)
	}
}

func TestClientGoneMidwayKeepsNothingHalf(t *testing.T) {
	m := newMemStore()
	old := m.put("old")
	k := startKeep(t, m)

	c := k.raw(testToken)
	send(c, doorWrite, writeHead(sumOf("abcdef"), 6))
	send(c, doorContent, []byte("abc"))
	c.Close()

	c = k.raw(testToken)
	send(c, doorName, make([]byte, 32)) // and no "D": nothing goes
	c.Close()

	c = k.raw(testToken)
	c.Write([]byte{doorWrite, 0, 0}) // half a frame
	c.Close()

	s := k.dial()
	have, err := s.Have([]Sum{sumOf("abcdef"), sumOf("abc"), old})
	if err != nil || have[0] || have[1] || !have[2] {
		t.Error(have, err)
	}
	// a reader that fails leaves the door usable
	broken := errors.New("broken")
	err = s.Write(sumOf("abcdef"), 6, nobody, io.MultiReader(strings.NewReader("abc"), errReader{broken}))
	if !errors.Is(err, broken) {
		t.Error(err)
	}
	if err := s.Write(sumOf("ab"), 2, nobody, strings.NewReader("ab")); err != nil {
		t.Error(err)
	}
	// and it is with the store now, not on its way
	if have, err := s.Have([]Sum{sumOf("ab")}); err != nil || !have[0] {
		t.Error("not kept", err)
	}
	k.end()
	if _, ok := m.get(sumOf("abc")); ok || len(m.files) != 2 || len(m.drops) != 0 {
		t.Error(len(m.files), m.drops)
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestSocketInPlaceIsNotReplaced(t *testing.T) {
	useKeepStore(t, func(func()) (Store, error) { return newMemStore(), nil })
	for what, put := range map[string]func(string){
		"a socket": func(p string) {
			l, err := net.Listen("unix", p)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { l.Close() })
		},
		"a file": func(p string) { os.WriteFile(p, []byte("x"), 0o600) },
		"a link": func(p string) { os.Symlink(p+"-elsewhere", p) },
	} {
		socket := filepath.Join(shortDir(t), "d")
		put(socket)
		before, _ := os.Lstat(socket)
		head := testHead()
		head["token"] = testToken
		code, out, _ := runCmd(&newInput().head(head).Buffer, "keep", "--cache", testCacheDir(t), "--door", socket)
		after, err := os.Lstat(socket)
		if code != exitGivenUp || !strings.Contains(out, `"code":"io"`) || strings.Contains(out, `"ready":`) || strings.Contains(out, socket) {
			t.Errorf("%s: %d %q", what, code, out)
		}
		if err != nil || !os.SameFile(before, after) {
			t.Errorf("%s: replaced", what)
		}
	}
}

func TestNoMoreThanItsShare(t *testing.T) {
	m := newMemStore()
	m.limit = 100
	k := startKeep(t, m)
	c := k.raw(testToken)
	send(c, doorWrite, writeHead(Sum{1}, 1<<40))
	// the answer comes at the cap, while the client still has all to send
	wantFrame(t, c, doorFull)
	for range 32 {
		send(c, doorContent, make([]byte, maxFrame))
	}
	send(c, doorContentEnd, nil)
	send(c, doorHave, make([]byte, 32))
	wantFrame(t, c, doorHaveAnswer)
	k.end()
	if m.used() != 0 {
		t.Error("kept", m.used())
	}
}

func TestSilentClientDoesNotHoldTheDoor(t *testing.T) {
	set(t, &doorTokenWait, time.Second)
	k := startKeep(t, newMemStore())
	silent := make([]net.Conn, 3*maxUnproven)
	for i := range silent {
		silent[i] = k.raw("")
	}
	slow := k.raw("")
	slow.Write([]byte{doorToken}) // part of a token is no token
	start := time.Now()
	if _, err := k.dial().Have([]Sum{{}}); err != nil {
		t.Fatal(err)
	}
	// only so many may wait: the oldest went at once, not after its wait
	for _, c := range silent[:2*maxUnproven] {
		wantHungUp(t, c, "one of too many")
	}
	if time.Since(start) > doorTokenWait/2 {
		t.Error("they waited", time.Since(start))
	}
	for _, c := range append(silent[2*maxUnproven:], slow) {
		wantHungUp(t, c, "silent")
	}
}

// "lay" is rightly silent towards the door while tar or the engine is slow.
func TestSilenceAfterTheTokenIsNoReason(t *testing.T) {
	set(t, &doorTokenWait, 100*time.Millisecond)
	set(t, &silence, 100*time.Millisecond)
	k := startKeep(t, newMemStore())
	c := k.raw(testToken)
	time.Sleep(300 * time.Millisecond)
	send(c, doorWrite, writeHead(sumOf("ab"), 2))
	time.Sleep(300 * time.Millisecond)
	send(c, doorContent, []byte("ab"))
	time.Sleep(300 * time.Millisecond)
	send(c, doorContentEnd, nil)
	wantFrame(t, c, doorKept)
}

func TestTokenLongerThanItsFrameIsBadInput(t *testing.T) {
	head := testHead()
	head["token"] = strings.Repeat("t", maxTokenFrame+1)
	socket := filepath.Join(shortDir(t), "d")
	code, out, _ := runCmd(&newInput().head(head).Buffer, "keep", "--cache", testCacheDir(t), "--door", socket)
	if code != exitGivenUp || !strings.Contains(out, `"code":"bad-input"`) {
		t.Error(code, out)
	}
}

func TestDoorHangsUpOnWhatHasNoPlace(t *testing.T) {
	set(t, &maxNamed, 4)
	m := newMemStore()
	k := startKeep(t, m)
	for what, frames := range map[string][][2]any{
		"unknown":            {{byte('z'), 0}},
		"an answer":          {{doorKept, 0}},
		"content without W":  {{doorContent, 1}},
		"half a checksum":    {{doorHave, 33}},
		"too many checksums": {{doorHave, 32 * (maxSums + 1)}},
		"short R":            {{doorRead, 31}},
		"long R":             {{doorRead, 33}},
		"short W":            {{doorWrite, 39}},
		"D with something":   {{doorDrop, 1}},
		"D with too much":    {{doorDrop, 2}},
		"F with something":   {{doorFinish, 1}},
		"too many to keep":   {{doorName, 32 * 3}, {doorName, 32 * 2}},
		"odd names":          {{doorName, 5}},
		"a second token":     {{doorToken, 5}},
	} {
		c := k.raw(testToken)
		for _, f := range frames {
			send(c, f[0].(byte), make([]byte, f[1].(int)))
		}
		wantHungUp(t, c, what)
		c.Close()
	}
	for what, f := range map[string]func(net.Conn){
		"a size below 0": func(c net.Conn) { send(c, doorWrite, writeHead(Sum{}, 1<<63)) },
		"more than said": func(c net.Conn) {
			send(c, doorWrite, writeHead(Sum{}, 2))
			send(c, doorContent, []byte("abcd"))
		},
		"an empty piece": func(c net.Conn) {
			send(c, doorWrite, writeHead(Sum{}, 2))
			send(c, doorContent, nil)
		},
		"another frame in a W": func(c net.Conn) {
			send(c, doorWrite, writeHead(Sum{}, 2))
			send(c, doorHave, nil)
		},
	} {
		c := k.raw(testToken)
		f(c)
		wantHungUp(t, c, what)
		c.Close()
	}
	k.end()
	if len(m.files)+len(m.drops) != 0 {
		t.Error(m.files, m.drops)
	}
}

// lively opens a file for long and says so.
type lively struct {
	*memStore
	lives int
	pause time.Duration
}

func (s *lively) Read(sum Sum, alive func(), w io.Writer) error {
	for range s.lives {
		time.Sleep(s.pause)
		alive()
	}
	return s.memStore.Read(sum, func() {}, w)
}

// Write makes room for long, and takes none of r meanwhile.
func (s *lively) Write(sum Sum, size int64, alive func(), r io.Reader) error {
	for range s.lives {
		time.Sleep(s.pause)
		alive()
	}
	return s.memStore.Write(sum, size, nobody, r)
}

func (s *lively) Finish(alive func()) (Use, error) {
	for range s.lives {
		time.Sleep(s.pause)
		alive()
	}
	return s.memStore.Finish(nobody)
}

func TestSignsOfLifeWhileRoomIsMade(t *testing.T) {
	set(t, &silence, 200*time.Millisecond)
	set(t, &doorEvery, 0)
	k := startKeep(t, &lively{newMemStore(), 10, 50 * time.Millisecond})
	s := k.dial()
	long := strings.Repeat("x", 8*maxFrame) // more than the socket holds
	sent := &counting{r: strings.NewReader(long)}
	lives, whileSending := 0, 0
	alive := func() {
		lives++
		if sent.n.Load() < int64(len(long)) {
			whileSending++
		}
	}
	if err := s.Write(sumOf(long), int64(len(long)), alive, sent); err != nil || lives != 10 || whileSending == 0 {
		t.Error("write:", err, lives, whileSending)
	}
	lives = 0
	if _, err := s.Finish(func() { lives++ }); err != nil || lives != 10 {
		t.Error("finish:", err, lives)
	}
}

type counting struct {
	r io.Reader
	n atomic.Int64
}

func (c *counting) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n.Add(int64(n))
	return n, err
}

// Signs of life never fill the socket of a client that isn't reading.
func TestSignsOfLifeAreFew(t *testing.T) {
	s := &lively{newMemStore(), 5000, 0}
	sum := s.put("x")
	k := startKeep(t, s)
	c := k.raw(testToken)
	send(c, doorRead, sum[:])
	for _, want := range []byte{doorStill, doorContent} {
		if typ, _, err := readFrame(c); err != nil || typ != want {
			t.Fatalf("want %q, got %q %v", want, typ, err)
		}
	}
}

func TestSignsOfLifeThroughTheDoor(t *testing.T) {
	set(t, &silence, 200*time.Millisecond)
	set(t, &doorEvery, 0)
	s := &lively{newMemStore(), 10, 50 * time.Millisecond} // longer than silence in all
	sum := s.put("long")
	k := startKeep(t, s)
	lives := 0
	var out bytes.Buffer
	if err := k.dial().Read(sum, func() { lives++ }, &out); err != nil || out.String() != "long" || lives != 10 {
		t.Error(err, out.String(), lives)
	}
}

func TestStoreIsOpenedAgainAfterFinish(t *testing.T) {
	var stores []*memStore
	useKeepStore(t, func(alive func()) (Store, error) {
		alive()
		stores = append(stores, newMemStore())
		return stores[len(stores)-1], nil
	})
	k := runKeeping(t, filepath.Join(shortDir(t), "d"))
	for range 2 {
		s := k.dial()
		if _, err := s.Have([]Sum{{}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Finish(nobody); err != nil {
			t.Fatal(err)
		}
	}
	k.end()
	if len(stores) != 2 || stores[0].finished != 1 || stores[1].finished != 1 {
		t.Error(len(stores))
	}
	// the numbers of the last "F"
	if !strings.HasPrefix(k.last, `{"end":{"used":0,"agents":1,`) {
		t.Errorf("the end line: %q", k.last)
	}
}

// What the store can't do is keep's answer instead of "ready".
func TestKeepWithoutAStoreHasNoDoor(t *testing.T) {
	for code, x := range map[string]struct {
		err  error
		exit int
	}{
		"busy":     {errBusy, exitNoCache},
		"not-ours": {noCache("not-ours", "the folder is somebody else's"), exitNoCache},
		"io":       {gaveUp("io", "cannot open the lock"), exitGivenUp},
	} {
		useKeepStore(t, func(func()) (Store, error) { return nil, x.err })
		socket := filepath.Join(shortDir(t), "d")
		head := testHead()
		head["token"] = testToken
		exit, out, _ := runCmd(&newInput().head(head).Buffer, "keep", "--cache", testCacheDir(t), "--door", socket)
		if exit != x.exit || !strings.HasPrefix(out, `{"failed":{"code":"`+code+`"`) || strings.Count(out, "\n") != 1 {
			t.Errorf("%s: %d %q", code, exit, out)
		}
		if _, err := os.Lstat(socket); !os.IsNotExist(err) {
			t.Error(code, "a socket is there")
		}
	}
}

// keeper answers as a test says, one answer for each frame of a request.
func keeper(t *testing.T, answer func(typ byte, c net.Conn)) Store {
	socket := filepath.Join(shortDir(t), "d")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		for {
			typ, _, err := readFrame(c)
			if err != nil {
				return
			}
			if typ != doorToken {
				answer(typ, c)
			}
		}
	}()
	s, err := dialDoor(socket, testToken)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSignOfLifeBeforeAnAnswerIsNoAnswer(t *testing.T) {
	s := keeper(t, func(typ byte, c net.Conn) {
		if typ == doorName || typ == doorWrite || typ == doorContent {
			return
		}
		send(c, doorStill, nil)
		send(c, doorStill, nil)
		switch typ {
		case doorHave:
			send(c, doorHaveAnswer, []byte{1})
		case doorRead:
			send(c, doorGone, nil)
		case doorContentEnd:
			send(c, doorKept, nil)
		case doorDrop:
			send(c, doorDropped, nil)
		case doorFinish:
			send(c, doorUse, []byte(`{"used":5,"agents":1,"kept":true,"why":""}`))
		}
	})
	lives := 0
	alive := func() { lives++ }
	if have, err := s.Have([]Sum{{}}); err != nil || !have[0] {
		t.Error(have, err)
	}
	if err := s.Read(Sum{}, alive, io.Discard); !errors.Is(err, ErrGone) || lives != 2 {
		t.Error(err, lives)
	}
	if err := s.Drop([]Sum{{}}, false, alive); err != nil || lives != 4 {
		t.Error(err, lives)
	}
	if use, err := s.Finish(alive); err != nil || use != (Use{Used: 5, Agents: 1, Kept: true}) || lives != 6 {
		t.Error(use, err, lives)
	}
}

func TestKeeperThatIsWrongIsGivenUp(t *testing.T) {
	set(t, &silence, 200*time.Millisecond)
	set(t, &doorAnswerAtMost, 400*time.Millisecond)
	have := func(s Store) error { _, err := s.Have([]Sum{{}}); return err }
	read := func(s Store) error { return s.Read(Sum{}, nobody, io.Discard) }
	finish := func(s Store) error { _, err := s.Finish(nobody); return err }
	frames := func(f ...[2]string) func(byte, net.Conn) {
		return func(_ byte, c net.Conn) {
			for _, x := range f {
				send(c, x[0][0], []byte(x[1]))
			}
		}
	}
	for what, x := range map[string]struct {
		answer func(byte, net.Conn)
		ask    func(Store) error
	}{
		"silent": {frames(), have},
		"at work for ever": {func(_ byte, c net.Conn) {
			for writeFrame(c, doorStill, nil) == nil {
				time.Sleep(20 * time.Millisecond)
			}
		}, have},
		"two for one":         {frames([2]string{"q", "\x01\x00"}), have},
		"neither 0 nor 1":     {frames([2]string{"q", "\x02"}), have},
		"another answer":      {frames([2]string{"d", ""}), have},
		"a sign that is full": {frames([2]string{"s", "x"}, [2]string{"q", "\x01"}), have},
		"gone midway":         {frames([2]string{"C", "a"}, [2]string{"x", ""}), read},
		"an empty piece":      {frames([2]string{"C", ""}, [2]string{"c", ""}), read},
		"a made up why":       {frames([2]string{"e", `{"why":"/home/x"}`}), finish},
		"below 0":             {frames([2]string{"e", `{"used":-1}`}), finish},
		"no JSON":             {frames([2]string{"e", `x`}), finish},
	} {
		s := keeper(t, x.answer)
		err := x.ask(s)
		var f *failure
		if !errors.As(err, &f) || f.exit != exitGivenUp || errors.Is(err, ErrGone) {
			t.Errorf("%s: %v", what, err)
		}
		// and it stays given up
		if err := have(s); err == nil {
			t.Errorf("%s: asked again", what)
		}
	}
}

// A list may name so many files, and all of them are named before one "D".
func TestDoorTakesAsManyNamesAsAListHas(t *testing.T) {
	if maxNamed != maxEntries {
		t.Fatal(maxNamed, "names,", maxEntries, "entries")
	}
}

// A client that takes nothing of what it is told is hung up on, and for good:
// no frame follows one that may have gone out by half.
func TestClientThatTakesNoAnswersIsHungUpOn(t *testing.T) {
	set(t, &doorEvery, 0)
	set(t, &doorTaken, 100*time.Millisecond)
	for name, say := range map[string]func(p *peer) error{
		"signs of life": func(p *peer) error {
			for range 100 {
				p.alive()
			}
			return p.send(doorKept, nil)
		},
		"answers": func(p *peer) error { return p.send(doorHaveAnswer, make([]byte, 5000)) },
	} {
		l, err := net.Listen("unix", filepath.Join(shortDir(t), "d"))
		must(t, err)
		client, err := net.Dial("unix", l.Addr().String())
		must(t, err)
		c, err := l.Accept()
		must(t, err)
		l.Close()
		t.Cleanup(func() { client.Close(); c.Close() })
		p := newPeer(c)
		failed := make(chan error, 1)
		go func() {
			var err error
			for err == nil {
				err = say(p)
			}
			failed <- err
		}()
		select {
		case <-failed:
		case <-time.After(3 * time.Second):
			t.Errorf("%s: not hung up on", name)
			continue
		}
		if p.send(doorKept, nil) == nil {
			t.Errorf("%s: a frame after the one that wasn't taken", name)
		}
		// whole frames, at most the last one is cut, and then the end
		client.SetReadDeadline(time.Now().Add(5 * time.Second))
		for err = nil; err == nil; {
			_, _, err = readFrame(client)
		}
		if codeOf(err) != "bad-input" && err != io.EOF {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Contents may wait: "lay" takes none while tar is slow.
func TestSlowReaderOfContentsIsNotHungUpOn(t *testing.T) {
	set(t, &doorTaken, 50*time.Millisecond)
	m := newMemStore()
	long := strings.Repeat("x", 3*maxFrame)
	sum := m.put(long)
	c := startKeep(t, m).raw(testToken)
	send(c, doorRead, sum[:])
	time.Sleep(300 * time.Millisecond)
	n := 0
	for {
		typ, p, err := answerFrame(c)
		if err != nil {
			t.Fatal(err)
		}
		if typ == doorContentEnd {
			break
		}
		n += len(p)
	}
	if n != len(long) {
		t.Fatal(n)
	}
}

func TestDoorKnowsEachWhy(t *testing.T) {
	for why, known := range map[string]bool{"": true, "too-large": true, "no-room": true, "disk-full": true, "failed": true, "else": false} {
		s := keeper(t, func(typ byte, c net.Conn) {
			if typ == doorFinish {
				b, _ := json.Marshal(Use{Used: 1, Agents: 1, Kept: why == "", Why: why})
				send(c, doorUse, b)
			}
		})
		if use, err := s.Finish(nobody); (err == nil) != known || known && use.Why != why {
			t.Errorf("%q: %+v %v", why, use, err)
		}
	}
}
