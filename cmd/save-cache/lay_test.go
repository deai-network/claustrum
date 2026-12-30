package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// member is one member of an archive, as a reader sees it.
type member struct {
	Kind        byte // as in Entry
	Mode        int64
	Size, Mtime int64
	UID, GID    int
	User, Group string
	Path        string
	Target      string
	Dev         [2]int64
	Contents    string
}

func kindOf(typ byte) byte {
	switch typ {
	case tar.TypeReg:
		return 'f'
	case tar.TypeDir:
		return 'd'
	case tar.TypeSymlink:
		return 'l'
	case tar.TypeLink:
		return 'h'
	}
	return 'o'
}

// membersOf reads a whole gzip tar.
func membersOf(t *testing.T, targz []byte) []member {
	t.Helper()
	z, err := gzip.NewReader(bytes.NewReader(targz))
	if err != nil {
		t.Fatal(err)
	}
	var all []member
	for r := tar.NewReader(z); ; {
		h, err := r.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		contents, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, member{kindOf(h.Typeflag), h.Mode, h.Size, h.ModTime.Unix(), h.Uid, h.Gid,
			h.Uname, h.Gname, h.Name, h.Linkname, [2]int64{h.Devmajor, h.Devminor}, string(contents)})
	}
	if _, err := io.Copy(io.Discard, z); err != nil {
		t.Fatal(err)
	}
	return all
}

// giveThe is what the engine answers with: the entries with these contents, in
// this order, as it writes them itself.
func giveThe(entries List, contents map[Sum]string) []byte {
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	w := tar.NewWriter(z)
	for _, e := range entries {
		h := &tar.Header{Typeflag: tar.TypeReg, Name: e.Path, Size: e.Size, Mode: 0o600, Format: tar.FormatGNU}
		if e.Kind == 'o' {
			h.Typeflag, h.Size, h.Devmajor, h.Devminor = tar.TypeChar, 0, 1, 7
		}
		err := w.WriteHeader(h)
		if err == nil && e.Kind == 'f' {
			_, err = io.WriteString(w, contents[e.Sum])
		}
		if err != nil {
			panic(err)
		}
	}
	if err := errors.Join(w.Close(), z.Close()); err != nil {
		panic(err)
	}
	return out.Bytes()
}

// line is a line of descriptor 4.
type line struct {
	Want   *string
	At     *int
	End    *layEnd
	Failed *failure
}

func linesOf(t *testing.T, back string) []line {
	t.Helper()
	var all []line
	for s := range strings.Lines(back) {
		var l line
		if err := json.Unmarshal([]byte(s), &l); err != nil {
			t.Fatal(err, s)
		}
		all = append(all, l)
	}
	return all
}

// wants is what was asked for, one string for each time.
func wants(t *testing.T, back string) []string {
	all := []string{}
	for _, l := range linesOf(t, back) {
		if l.Want != nil {
			all = append(all, *l.Want)
		}
	}
	return all
}

// lastEnd is the last line, which has to be an end.
func lastEnd(t *testing.T, back string) layEnd {
	t.Helper()
	all := linesOf(t, back)
	if len(all) == 0 || all[len(all)-1].End == nil {
		t.Fatalf("no end: %q", back)
	}
	return *all[len(all)-1].End
}

// failedAs is the code of the last line; "" when it is no failure.
func failedAs(t *testing.T, back string) string {
	t.Helper()
	all := linesOf(t, back)
	if len(all) == 0 || all[len(all)-1].Failed == nil {
		return ""
	}
	return all[len(all)-1].Failed.Code
}

func layCmd(t *testing.T, in *input) (code int, stdout, back string) {
	t.Helper()
	return runCmd(&in.Buffer, "lay", "--cache", testCacheDir(t))
}

func smallList() *listBuilder {
	return listOf().dir(".").dir("d").file("d/a", "aaaa").file("d/b", "bb").link("l", "d/a").
		hard("h", "d/a").file("empty", "").other("null")
}

var smallContents = map[Sum]string{sumOf("aaaa"): "aaaa", sumOf("bb"): "bb", sumOf(""): ""}

func pick(l List, at ...int) List {
	var some List
	for _, i := range at {
		some = append(some, l[i])
	}
	return some
}

func TestFullCacheAsksForNothing(t *testing.T) {
	m := newMemStore()
	useStore(t, m)
	for _, s := range smallContents {
		m.put(s)
	}
	l := smallList()
	l.list = l.list[:7] // without the device
	l.list[1].Mode = 0o500
	code, out, back := layCmd(t, newInput().head(testHead()).list(l.gz()))
	if code != 0 {
		t.Fatal(code, back)
	}
	if got := wants(t, back); !slices.Equal(got, []string{""}) {
		t.Errorf("asked for %q", got)
	}
	end := lastEnd(t, back)
	if want := (layEnd{CacheBytes: 6, Use: Use{Used: 6, Agents: 1, Kept: true}}); end != want {
		t.Errorf("end %+v", end)
	}
	of := func(kind byte, path string, mode int64, contents, target string) member {
		return member{Kind: kind, Mode: mode, Size: int64(len(contents)), Mtime: 1_700_000_000, UID: 1000, GID: 1000,
			User: "agent", Group: "agents", Path: path, Target: target, Contents: contents}
	}
	want := []member{
		of('d', "./", 0o755, "", ""), of('d', "./d/", 0o700, "", ""), of('l', "./l", 0o777, "", "d/a"),
		of('f', "./d/a", 0o644, "aaaa", ""), of('f', "./d/b", 0o644, "bb", ""), of('f', "./empty", 0o644, "", ""),
		of('h', "./h", 0o644, "", "./d/a"),
		of('d', "./", 0o755, "", ""), of('d', "./d/", 0o500, "", ""),
	}
	if got := membersOf(t, []byte(out)); !reflect.DeepEqual(got, want) {
		t.Errorf("got\n%+v\nwant\n%+v", got, want)
	}
	if m.finished != 1 || len(m.drops) != 0 || len(m.writes) != 0 {
		t.Error("the store:", m.finished, m.drops, m.writes)
	}
}

func TestEmptyCacheAsksForEverything(t *testing.T) {
	m := newMemStore()
	useStore(t, m)
	l := smallList()
	given := giveThe(pick(l.list, 7, 6, 3, 2), smallContents) // the engine's order is its own
	code, out, back := layCmd(t, newInput().head(testHead()).list(l.gz()).frame(frameGiven, nil).given(given))
	if code != 0 {
		t.Fatal(code, back)
	}
	if got := wants(t, back); !slices.Equal(got, []string{"2-3,6-7", ""}) {
		t.Errorf("asked for %q", got)
	}
	if end := lastEnd(t, back); end.CacheBytes != 0 || end.ServerBytes != 6 || !end.Kept {
		t.Errorf("end %+v", end)
	}
	got := map[string]member{}
	for _, m := range membersOf(t, []byte(out)) {
		got[m.Path] = m
	}
	if m := got["./null"]; m.Kind != 'o' || m.Dev != [2]int64{1, 7} || m.Mode != 0o600 || m.User != "agent" {
		t.Errorf("the device: %+v", m)
	}
	if m := got["./d/a"]; m.Contents != "aaaa" || m.Mode != 0o644 || m.Mtime != 1_700_000_000 {
		t.Errorf("a file has the list's values: %+v", m)
	}
	if len(got) != 8 {
		t.Error(len(got))
	}
}

func TestGivenIsKept(t *testing.T) {
	m := newMemStore()
	useStore(t, m)
	m.put("aaaa")
	l := smallList()
	in := newInput().head(testHead()).list(l.gz()).given(giveThe(pick(l.list, 3, 6, 7), smallContents))
	if code, _, back := layCmd(t, in); code != 0 || !slices.Equal(wants(t, back), []string{"3,6-7", ""}) {
		t.Fatal(code, back)
	}
	for sum, s := range smallContents {
		if got, ok := m.get(sum); !ok || got != s {
			t.Errorf("%q isn't kept", s)
		}
	}
	// and the next time nothing but the device is asked for
	in = newInput().head(testHead()).list(l.gz()).given(giveThe(pick(l.list, 7), nil))
	if code, _, back := layCmd(t, in); code != 0 || !slices.Equal(wants(t, back), []string{"7", ""}) {
		t.Error(code, back)
	}
}

func TestDamagedLaterIsAskedForAgain(t *testing.T) {
	m := newMemStore()
	useStore(t, m)
	m.damage(m.put("aaaa"))
	m.put("")
	l := smallList().file("same", "aaaa")
	in := newInput().head(testHead()).list(l.gz()).
		given(giveThe(pick(l.list, 3, 7), smallContents)).
		given(giveThe(pick(l.list, 8, 2), smallContents))
	code, out, back := layCmd(t, in)
	if code != 0 {
		t.Fatal(code, back)
	}
	if got := wants(t, back); !slices.Equal(got, []string{"3,7", "2,8", ""}) {
		t.Errorf("asked for %q", got)
	}
	if end := lastEnd(t, back); end.Thrown != 1 || end.CacheBytes != 0 || end.ServerBytes != 10 {
		t.Errorf("end %+v", end)
	}
	n := 0
	for _, m := range membersOf(t, []byte(out)) {
		if m.Contents == "aaaa" {
			n++
		}
	}
	if n != 2 {
		t.Error("files with the contents:", n)
	}
	if _, ok := m.get(sumOf("aaaa")); !ok {
		t.Error("what was given again isn't kept")
	}
}

func TestGivenWithWrongSumIsDamaged(t *testing.T) {
	l := smallList()
	longer := l.list[2]
	longer.Size = 5
	for name, given := range map[string][]byte{
		"other contents": giveThe(pick(l.list, 2), map[Sum]string{sumOf("aaaa"): "aaab"}),
		"longer":         giveThe(List{longer}, map[Sum]string{sumOf("aaaa"): "aaaaa"}),
	} {
		m := newMemStore()
		useStore(t, m)
		m.put("bb")
		m.put("")
		one := &listBuilder{list: l.list[:7]}
		code, out, back := layCmd(t, newInput().head(testHead()).list(one.gz()).given(given))
		if code != exitGivenUp || failedAs(t, back) != "damaged" {
			t.Errorf("%s: %d %q", name, code, back)
		}
		if isWhole([]byte(out)) {
			t.Errorf("%s: the archive has its end", name)
		}
		if _, ok := m.get(sumOf("aaaa")); ok || m.finished != 1 {
			t.Errorf("%s: kept, or the store wasn't ended", name)
		}
	}
}

// What the cache itself gives is compared too.
func TestKeptWithWrongSumIsDamaged(t *testing.T) {
	for _, kept := range []string{"aaab", "aaa", "aaaaa", ""} {
		m := newMemStore()
		useStore(t, m)
		m.files[sumOf("aaaa")] = []byte(kept)
		code, out, back := layCmd(t, newInput().head(testHead()).list(listOf().file("a", "aaaa").gz()))
		if code != exitGivenUp || failedAs(t, back) != "damaged" || isWhole([]byte(out)) {
			t.Errorf("%q: %d %q", kept, code, back)
		}
	}
	// a list whose size is not that of the contents it names
	l := listOf().file("a", "aaaa")
	l.list[0].Size = 5
	m := newMemStore()
	m.put("aaaa")
	useStore(t, m)
	if code, out, back := layCmd(t, newInput().head(testHead()).list(l.gz())); code != exitGivenUp ||
		failedAs(t, back) != "damaged" || isWhole([]byte(out)) {
		t.Error(code, back)
	}
}

func TestGivenOtherThanAskedForIsBadInput(t *testing.T) {
	l := smallList()
	whole := giveThe(pick(l.list, 2, 3, 6, 7), smallContents)
	asDevice := l.list[2]
	asDevice.Kind = 'o'
	for name, given := range map[string][]byte{
		"one is missing": giveThe(pick(l.list, 2, 3, 6), smallContents),
		"one twice":      giveThe(pick(l.list, 2, 2, 3, 6, 7), smallContents),
		"a stranger":     giveThe(append(pick(l.list, 2, 3, 6, 7), Entry{Kind: 'f', Path: "x"}), smallContents),
		"another kind":   giveThe(List{asDevice, l.list[3], l.list[6], l.list[7]}, smallContents),
		"no tar":         gzipOf(bytes.Repeat([]byte("x"), 2000)),
		"no gzip":        []byte("no gzip"),
		"cut":            whole[:len(whole)-6],
	} {
		useStore(t, newMemStore())
		code, out, back := layCmd(t, newInput().head(testHead()).list(l.gz()).given(given))
		if code != exitGivenUp || failedAs(t, back) != "bad-input" || isWhole([]byte(out)) {
			t.Errorf("%s: %d %q", name, code, back)
		}
	}
}

func TestListThatLeadsOutIsBadInput(t *testing.T) {
	for _, l := range []*listBuilder{
		listOf().file("/etc/x", ""), listOf().dir("../x"), listOf().link("a/../../x", "y"), listOf().other(""),
		listOf().file("a", "").hard("h", "../a"), listOf().file("a", "").hard("h", "/a"), listOf().hard("h", "nothing"),
		listOf().dir("d").hard("h", "d"),
	} {
		m := newMemStore()
		useStore(t, m)
		m.put("")
		code, out, back := layCmd(t, newInput().head(testHead()).list(l.gz()))
		if code != exitGivenUp || failedAs(t, back) != "bad-input" || out != "" {
			t.Errorf("%q: %d %q", l.list[len(l.list)-1].Path, code, back)
		}
	}
	// a link's text is the folder's own affair
	useStore(t, newMemStore())
	if code, _, back := layCmd(t, newInput().head(testHead()).list(listOf().link("l", "/etc/../x").gz())); code != 0 {
		t.Error(back)
	}
}

func TestFullCacheDiskStillLays(t *testing.T) {
	m := newMemStore()
	useStore(t, m)
	m.limit = 3
	l := smallList()
	in := newInput().head(testHead()).list(l.gz()).given(giveThe(pick(l.list, 2, 3, 6, 7), smallContents))
	code, out, back := layCmd(t, in)
	if code != 0 {
		t.Fatal(code, back)
	}
	if end := lastEnd(t, back); end.Kept || end.Why != "no-room" || end.ServerBytes != 6 {
		t.Errorf("end %+v", end)
	}
	if got := membersOf(t, []byte(out)); len(got) != 10 || got[3].Contents != "aaaa" {
		t.Errorf("%+v", got)
	}
}

// cutWriter takes n bytes and is gone then, as tar when it ends.
type cutWriter struct{ n int }

func (c *cutWriter) Write(b []byte) (int, error) {
	if c.n -= len(b); c.n < 0 {
		return 0, &os.PathError{Op: "write", Path: "|1", Err: syscall.EPIPE}
	}
	return len(b), nil
}

func TestTarGoneEndsTheProgram(t *testing.T) {
	big := strings.Repeat("0123456789abcdef", 1<<18) // 4 MiB
	l := listOf().file("big", big).file("small", "x")
	for name, in := range map[string]*input{
		"from the cache": newInput().head(testHead()).list(l.gz()).given(giveThe(pick(l.list, 1), map[Sum]string{sumOf("x"): "x"})),
		"given":          newInput().head(testHead()).list(l.gz()).given(giveThe(l.list, map[Sum]string{sumOf(big): big, sumOf("x"): "x"})),
	} {
		m := newMemStore()
		useStore(t, m)
		if name == "from the cache" {
			m.put(big)
		}
		var back bytes.Buffer
		code := runProgram([]string{"lay", "--cache", testCacheDir(t)}, &in.Buffer, &cutWriter{1 << 20}, &back, io.Discard)
		if code != exitGivenUp || failedAs(t, back.String()) != "io" || strings.Contains(back.String(), `"end"`) {
			t.Errorf("%s: %d %q", name, code, back.String())
		}
		if m.finished != 1 {
			t.Errorf("%s: the store wasn't ended", name)
		}
	}
}

// isWhole says whether a gzip tar has its end.
func isWhole(targz []byte) bool {
	z, err := gzip.NewReader(bytes.NewReader(targz))
	if err != nil {
		return false
	}
	_, err = io.Copy(io.Discard, z)
	return err == nil
}

// watched calls seen before each write.
type watched struct {
	io.Writer
	seen func([]byte)
}

func (w watched) Write(b []byte) (int, error) { w.seen(b); return w.Writer.Write(b) }

func TestLastLineComesBeforeTheArchivesEnd(t *testing.T) {
	m := newMemStore()
	useStore(t, m)
	m.put("x")
	in := newInput().head(testHead()).list(listOf().dir("d").file("d/x", "x").gz())
	var out, back bytes.Buffer
	var then []byte
	w := watched{&back, func(b []byte) {
		if bytes.Contains(b, []byte(`"end"`)) {
			then = bytes.Clone(out.Bytes())
		}
	}}
	if code := runProgram([]string{"lay", "--cache", testCacheDir(t)}, &in.Buffer, &out, w, io.Discard); code != 0 {
		t.Fatal(code, back.String())
	}
	if !isWhole(out.Bytes()) || isWhole(then) {
		t.Error("the archive's end isn't after the last line")
	}
	// all members are out by then: nothing but the end can fail after "end"
	z, err := gzip.NewReader(bytes.NewReader(then))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(z)
	if len(data) != 4*512 { // d, d/x and its contents, d again
		t.Errorf("%d bytes were out", len(data))
	}
}

// slowStore opens n packs before the first byte and writes in small pieces.
type slowStore struct {
	*memStore
	n      int
	before func()
}

func (s slowStore) Read(sum Sum, alive func(), w io.Writer) error {
	for range s.n {
		alive()
	}
	s.before()
	b := s.files[sum]
	for len(b) > 0 {
		if _, err := w.Write(b[:1]); err != nil {
			return err
		}
		b = b[1:]
	}
	return nil
}

func TestSignsOfLifeWhileALongFileIsOpened(t *testing.T) {
	old := lineEvery
	lineEvery = 0
	t.Cleanup(func() { lineEvery = old })
	var out, back bytes.Buffer
	count := func() int { return strings.Count(back.String(), `{"at":1}`) }
	m := newMemStore()
	m.put("aaaa")
	opened := 0
	useStore(t, slowStore{m, 5, func() {
		opened = count()
		if bytes.Contains(out.Bytes(), []byte("d/a")) {
			t.Error("the header went out before the file was opened")
		}
	}})
	in := newInput().head(testHead()).list(listOf().dir("d").file("d/a", "aaaa").gz())
	if code := runProgram([]string{"lay", "--cache", testCacheDir(t)}, &in.Buffer, &out, &back, io.Discard); code != 0 {
		t.Fatal(code, back.String())
	}
	if opened < 5 {
		t.Error("signs of life while it was opened:", opened)
	}
	if n := count() - opened; n < 4 {
		t.Error("signs of life while it was written:", n)
	}
}

// slowRoom makes room for long, before it takes a file and at its end.
type slowRoom struct {
	*memStore
	made func(alive func())
}

func (s slowRoom) Write(sum Sum, size int64, alive func(), r io.Reader) error {
	s.made(alive)
	return s.memStore.Write(sum, size, alive, r)
}

func (s slowRoom) Finish(alive func()) (Use, error) {
	s.made(alive)
	return s.memStore.Finish(alive)
}

func TestLaySaysItLivesWhileRoomIsMade(t *testing.T) {
	old := lineEvery
	lineEvery = 0
	t.Cleanup(func() { lineEvery = old })
	var out, back bytes.Buffer
	calls := 0
	useStore(t, slowRoom{newMemStore(), func(alive func()) {
		calls++
		before := strings.Count(back.String(), `{"at":`)
		alive()
		if strings.Count(back.String(), `{"at":`) != before+1 {
			t.Error("no sign of life in call", calls)
		}
	}})
	l := listOf().file("a", "aaaa")
	in := newInput().head(testHead()).list(l.gz()).given(giveThe(l.list, map[Sum]string{sumOf("aaaa"): "aaaa"}))
	if code := runProgram([]string{"lay", "--cache", testCacheDir(t)}, &in.Buffer, &out, &back, io.Discard); code != 0 || calls != 2 {
		t.Fatal(code, calls, back.String())
	}
}

func TestSignsOfLifeWhileTheStoreIsOpened(t *testing.T) {
	old := storeFor
	t.Cleanup(func() { storeFor = old })
	storeFor = func(_ *run, _ Head, alive func()) (Store, error) {
		alive()
		return nil, errBusy
	}
	code, out, back := layCmd(t, newInput().head(testHead()).list(smallList().gz()))
	if code != exitNoCache || out != "" || failedAs(t, back) != "busy" || !strings.HasPrefix(back, `{"at":0}`) {
		t.Error(code, back)
	}
}

// The engine reads long for what comes late in a save, and a long list takes its
// time on a slow line: each frame that is taken is answered, so that the engine
// can tell a program that waits from one that hangs.
func TestLaySaysItLivesForEachFrameItTakes(t *testing.T) {
	set(t, &lineEvery, 0)
	l := listOf().file("a", "aaaa")
	signs := func(listFrames, empty int) int {
		useStore(t, newMemStore())
		in := newInput().head(testHead())
		gz := l.gz()
		for i := range listFrames - 1 {
			in.frame(frameList, gz[i:i+1])
		}
		in.list(gz[listFrames-1:])
		for range empty {
			in.frame(frameGiven, nil)
		}
		in.given(giveThe(l.list, map[Sum]string{sumOf("aaaa"): "aaaa"}))
		code, _, back := layCmd(t, in)
		if code != 0 {
			t.Fatal(code, back)
		}
		return strings.Count(back, `{"at":`)
	}
	plain := signs(1, 0)
	if n := signs(1, 3); n != plain+3 {
		t.Error("signs of life for 3 empty frames:", n-plain)
	}
	if n := signs(4, 0); n != plain+3 {
		t.Error("signs of life for 3 more frames of the list:", n-plain)
	}
}

// badEnd is a store whose Finish fails too.
type badEnd struct{ *memStore }

func (b badEnd) Finish(func()) (Use, error) { return Use{}, gaveUp("io", "the store's own trouble") }

type badRead struct{ badEnd }

func (badRead) Read(Sum, func(), io.Writer) error { return errors.New("no more") }

func TestFirstFailureIsTold(t *testing.T) {
	useStore(t, badEnd{newMemStore()})
	l := listOf().file("a", "aaaa")
	given := giveThe(l.list, map[Sum]string{sumOf("aaaa"): "aaab"})
	if code, _, back := layCmd(t, newInput().head(testHead()).list(l.gz()).given(given)); code != exitGivenUp || failedAs(t, back) != "damaged" {
		t.Error(code, back)
	}
	// also when what went wrong has no code of its own
	m := newMemStore()
	m.put("aaaa")
	useStore(t, badRead{badEnd{m}})
	if _, _, back := layCmd(t, newInput().head(testHead()).list(l.gz())); strings.Contains(back, "own trouble") {
		t.Error(back)
	}
}

// Whoever starts it goes by the exit code and the last line, so they never say
// two things: with an "end" it is 0, else there is a "failed".
func TestEndAndExitCodeSayTheSame(t *testing.T) {
	m := newMemStore()
	useStore(t, m)
	m.put("aaaa")
	stdin := func() io.Reader { return newInput().head(testHead()).list(listOf().file("a", "aaaa").gz()) }
	dir := testCacheDir(t)
	_, whole, _ := runCmd(stdin(), "lay", "--cache", dir)
	ends := 0
	for n := range len(whole) + 1 {
		var back bytes.Buffer
		code := runProgram([]string{"lay", "--cache", dir}, stdin(), &cutWriter{n}, &back, io.Discard)
		all := linesOf(t, back.String())
		last := all[len(all)-1]
		if (code == exitDone) != (last.End != nil) || (code == exitGivenUp) != (last.Failed != nil) {
			t.Fatalf("tar takes %d of %d bytes: exit %d and %s", n, len(whole), code, back.String())
		}
		if last.End != nil {
			ends++
		}
	}
	if ends < 2 || ends > len(whole) {
		t.Error("ends:", ends, "of", len(whole))
	}
}

// failing is a store in which one kind of call fails; asked counts the calls of
// that kind.
type failing struct {
	*memStore
	at    string
	asked *int
}

func (s failing) fails(at string) error {
	if s.at != at {
		return nil
	}
	*s.asked++
	return gaveUp("io", "the store's own trouble")
}

func (s failing) Have(sums []Sum) ([]bool, error) {
	if err := s.fails("have"); err != nil {
		return nil, err
	}
	return s.memStore.Have(sums)
}

func (s failing) Read(sum Sum, alive func(), w io.Writer) error {
	if s.at == "read midway" {
		io.WriteString(w, "a")
		return s.fails(s.at)
	}
	if err := s.fails("read"); err != nil {
		return err
	}
	return s.memStore.Read(sum, alive, w)
}

func (s failing) Write(sum Sum, size int64, alive func(), r io.Reader) error {
	if err := s.fails("write"); err != nil {
		return err
	}
	if s.at == "write midway" {
		io.ReadFull(r, make([]byte, 2))
		return s.fails(s.at)
	}
	return s.memStore.Write(sum, size, alive, r)
}

func (s failing) Finish(alive func()) (Use, error) {
	if err := s.fails("finish"); err != nil {
		return Use{}, err
	}
	return s.memStore.Finish(alive)
}

// When the cache fails after something was asked for, the archive is still
// right: the engine gives what is missing, and the end says that it isn't kept.
func TestCacheThatFailsMidwayCostsNoLaying(t *testing.T) {
	texts := map[Sum]string{}
	for _, s := range []string{"aaaa", "bbbb", "cccc", "dddd"} {
		texts[sumOf(s)] = s
	}
	l := listOf().file("a", "aaaa").file("b", "bbbb").file("c", "cccc").file("d", "dddd")
	for at, want := range map[string]struct {
		wants []string
		used  int64
	}{
		"write": {[]string{"2-3", ""}, 8}, "write midway": {[]string{"2-3", ""}, 8},
		"finish": {[]string{"2-3", ""}, 0}, "read": {[]string{"2-3", "0-1", ""}, 8},
	} {
		m := newMemStore()
		m.put("aaaa")
		m.put("bbbb")
		asked := 0
		useStore(t, failing{m, at, &asked})
		in := newInput().head(testHead()).list(l.gz()).given(giveThe(l.list[2:], texts))
		if at == "read" {
			in.given(giveThe(l.list[:2], texts))
		}
		code, out, back := layCmd(t, in)
		if code != exitDone || !slices.Equal(wants(t, back), want.wants) || asked != 1 {
			t.Errorf("%s: %d, %d calls, %s", at, code, asked, back)
			continue
		}
		if end := lastEnd(t, back); end.Kept || end.Why != "failed" || end.Used != want.used && at != "read" || end.Thrown != 0 {
			t.Errorf("%s: %+v", at, end)
		}
		// numbers only where somebody counted
		if counted := strings.Contains(back, `"used"`) && strings.Contains(back, `"agents"`); counted != (at != "finish") ||
			!strings.Contains(back, `"kept":false`) {
			t.Errorf("%s: %s", at, back)
		}
		wantArchive(t, at, []byte(out), l.list)
	}
	// before anything was asked for, or with half a file written, it is a failure
	for _, at := range []string{"have", "read midway"} {
		m := newMemStore()
		m.put("aaaa")
		asked := 0
		useStore(t, failing{m, at, &asked})
		if code, out, back := layCmd(t, newInput().head(testHead()).list(listOf().file("a", "aaaa").gz())); code != exitGivenUp ||
			failedAs(t, back) != "io" || isWhole([]byte(out)) {
			t.Errorf("%s: %d %s", at, code, back)
		}
	}
}

// A silent engine ends it, and what it gave before is kept.
func TestSilentEngineEndsALaying(t *testing.T) {
	old := silence
	silence = 50 * time.Millisecond
	t.Cleanup(func() { silence = old })
	m := newMemStore()
	useStore(t, m)
	l := listOf().file("a", "aaaa").file("b", "bb")
	in := newInput().head(testHead()).list(l.gz())
	var raw bytes.Buffer
	z := gzip.NewWriter(&raw)
	w := tar.NewWriter(z)
	w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "a", Size: 4, Format: tar.FormatGNU})
	io.WriteString(w, "aaaa")
	w.Flush()
	z.Flush()
	in.frame(frameGiven, raw.Bytes())
	r, hold := io.Pipe()
	defer hold.Close()
	var out, back bytes.Buffer
	code := runProgram([]string{"lay", "--cache", testCacheDir(t)}, io.MultiReader(&in.Buffer, r), &out, &back, io.Discard)
	if code != exitGivenUp || failedAs(t, back.String()) != "broken-off" {
		t.Fatal(code, back.String())
	}
	if _, ok := m.get(sumOf("aaaa")); !ok || m.finished != 1 {
		t.Error("what was given isn't kept")
	}
}

// oddList has what archives have trouble with; the sizes stay small.
func oddList() (*listBuilder, map[Sum]string) {
	long := strings.Repeat("long name ", 25)
	contents := map[Sum]string{}
	l := listOf().dir(".").dir("ro").dir("ro/in")
	for i, name := range []string{
		"ro/file", "line\nbreak", "not \xff\xfe utf-8", "-rf", " space ", "back\\slash", `{"end":{}}`, "ro/in/" + long,
		strings.Repeat("n", 98), strings.Repeat("n", 99), strings.Repeat("d", 60) + "/" + strings.Repeat("e", 60), "1970", "suid", "far",
	} {
		s := strings.Repeat(fmt.Sprintf("%d-", i), i*300)
		l.file(name, s)
		contents[sumOf(s)] = s
	}
	l.link("link", "line\nbreak").link("long link", strings.Repeat("../", 60)+"\xfe").link("ro/up", "../far").
		hard("hard", "ro/file").hard("ro/in/hard", "ro/in/"+long).hard("hard link", "link")
	for i := range l.list {
		e := &l.list[i]
		switch e.Path {
		case "ro":
			e.Mode, e.Mtime = 0o555, 1_000_000_000
		case "ro/in":
			e.Mode, e.Mtime = 0o500, -5
		case "1970":
			e.Mtime = -86400 * 365 * 10
		case "suid":
			e.Mode, e.User, e.Group = 0o6755, strings.Repeat("u", 32), strings.Repeat("g", 31)
		case "far":
			e.Mtime, e.UID, e.GID = 1<<33, 3_000_000, 4_000_000_000
			e.User, e.Group = strings.Repeat("u", 31), strings.Repeat("g", 32)
		}
	}
	return l, contents
}

func layAll(t *testing.T, l *listBuilder, contents map[Sum]string) []byte {
	t.Helper()
	m := newMemStore()
	useStore(t, m)
	for _, s := range contents {
		m.put(s)
	}
	code, out, back := layCmd(t, newInput().head(testHead()).list(l.gz()))
	if code != 0 {
		t.Fatal(code, back)
	}
	return []byte(out)
}

// only is a gzip tar of those members of targz that take names, headers and all.
func only(t *testing.T, targz []byte, take func(name string) bool) []byte {
	t.Helper()
	z, err := gzip.NewReader(bytes.NewReader(targz))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	oz := gzip.NewWriter(&out)
	w := tar.NewWriter(oz)
	for r := tar.NewReader(z); ; {
		h, err := r.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if take(h.Name) {
			if err := w.WriteHeader(h); err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(w, r); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := errors.Join(w.Close(), oz.Close()); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// The archives that the engine itself wrote (testdata/make_joined.py), and
// those of "lay" for the same lists, whatever the cache had of them. Only the
// files may come in another order.
func TestArchiveEqualsJoined(t *testing.T) {
	lists, err := filepath.Glob("testdata/joined/*.list.gz")
	if err != nil || len(lists) != 20 {
		t.Fatal(len(lists), err)
	}
	inOrder := func(all []member) []member {
		first := slices.IndexFunc(all, func(m member) bool { return m.Kind == 'f' || m.Kind == 'o' })
		n := 0
		for first+n < len(all) && (all[first+n].Kind == 'f' || all[first+n].Kind == 'o') {
			n++
		}
		slices.SortFunc(all[first:first+n], func(a, b member) int { return strings.Compare(a.Path, b.Path) })
		return all
	}
	devices := 0
	for seed, name := range lists {
		gz, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		joined, err := os.ReadFile(strings.Replace(name, ".list.gz", ".tar.gz", 1))
		if err != nil {
			t.Fatal(err)
		}
		want := inOrder(membersOf(t, joined))
		contents := map[string]string{}
		for _, m := range want {
			contents[strings.TrimPrefix(m.Path, "./")] = m.Contents
			if m.Kind == 'o' {
				devices++
			}
		}
		list, err := readList(bytes.NewReader(gz))
		if err != nil {
			t.Fatal(err)
		}
		// of ten files the cache has kept of them, and damaged one of these
		for _, kept := range []int{0, 5, 10} {
			rng := rand.New(rand.NewPCG(uint64(seed), uint64(kept)))
			m := newMemStore()
			useStore(t, m)
			missing, damaged := map[string]bool{}, map[string]bool{}
			for _, e := range list {
				if e.Kind == 'f' && rng.IntN(10) < kept {
					m.put(contents[e.Path])
					if rng.IntN(10) == 0 {
						m.damage(e.Sum)
					}
				}
			}
			for _, e := range list {
				_, has := m.files[e.Sum]
				missing["./"+e.Path] = e.Kind == 'o' || e.Kind == 'f' && !has
				damaged["./"+e.Path] = e.Kind == 'f' && has && m.damaged[e.Sum]
			}
			in := newInput().head(testHead()).frame(frameList, gz).frame(frameListEnd, nil)
			for _, some := range []map[string]bool{missing, damaged} {
				given := only(t, joined, func(name string) bool { return some[name] })
				if slices.Contains(slices.Collect(maps.Values(some)), true) {
					in.given(given)
				}
			}
			code, out, back := layCmd(t, in)
			if code != 0 {
				t.Errorf("%s, %d kept: %d %q", name, kept, code, back)
				continue
			}
			got := inOrder(membersOf(t, []byte(out)))
			if len(got) != len(want) {
				t.Errorf("%s, %d kept: %d members, not %d", name, kept, len(got), len(want))
				continue
			}
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("%s, %d kept:\n got %+v\nwant %+v", name, kept, got[i], want[i])
				}
			}
			if in.Len() != 0 {
				t.Errorf("%s, %d kept: %d bytes unread", name, kept, in.Len())
			}
		}
	}
	if devices == 0 {
		t.Error("no archive has a device")
	}
}

// Both tars unpack the archive into the folder that the list describes.
func TestArchiveIsUnpackedByGNUAndBusyBox(t *testing.T) {
	l, contents := oddList()
	archive := layAll(t, l, contents)
	type owner struct {
		uid, gid    int
		user, group string
	}
	owners := map[string]owner{}
	for _, m := range membersOf(t, archive) {
		owners[m.Path] = owner{m.UID, m.GID, m.User, m.Group}
	}
	if o := owners["./far"]; o != (owner{3_000_000, 4_000_000_000, strings.Repeat("u", 31), ""}) {
		t.Errorf("owner %+v", o)
	}
	if o := owners["./suid"]; o != (owner{1000, 1000, "", strings.Repeat("g", 31)}) {
		t.Errorf("owner %+v", o)
	}
	for name, command := range map[string][]string{
		"GNU": {"tar", "-xzf", "-"}, "BusyBox": {"busybox", "tar", "-xzf", "-"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := exec.LookPath(command[0]); err != nil {
				t.Skip(command[0], "isn't here")
			}
			dir := t.TempDir()
			t.Cleanup(func() {
				os.Chmod(filepath.Join(dir, "ro"), 0o755)
				os.Chmod(filepath.Join(dir, "ro/in"), 0o755)
			})
			c := exec.Command(command[0], command[1:]...)
			c.Dir, c.Stdin = dir, bytes.NewReader(archive)
			if out, err := c.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			for _, e := range l.list {
				path := filepath.Join(dir, e.Path)
				st, err := os.Lstat(path)
				if err != nil {
					t.Error(err)
					continue
				}
				switch e.Kind {
				case 'f':
					b, err := os.ReadFile(path)
					if err != nil || sha256.Sum256(b) != e.Sum {
						t.Errorf("%q: other contents: %v", e.Path, err)
					}
					if st.Mode().Perm() != os.FileMode(e.Mode&0o777) {
						t.Errorf("%q: mode %v", e.Path, st.Mode())
					}
					if st.ModTime().Unix() != e.Mtime {
						t.Errorf("%q: time %v", e.Path, st.ModTime())
					}
				case 'd':
					// BusyBox gives a folder its mode only when it makes it; the
					// host sets the modes itself there
					if name == "GNU" && st.Mode().Perm() != os.FileMode(e.Mode&0o777) {
						t.Errorf("%q: mode %v", e.Path, st.Mode())
					}
					if name == "GNU" && st.ModTime().Unix() != e.Mtime {
						t.Errorf("%q: time %v", e.Path, st.ModTime())
					}
				case 'l':
					if to, err := os.Readlink(path); err != nil || to != e.Target {
						t.Errorf("%q: %q %v", e.Path, to, err)
					}
				case 'h':
					first, err := os.Lstat(filepath.Join(dir, e.Target))
					if err != nil || !os.SameFile(first, st) {
						t.Errorf("%q isn't %q", e.Path, e.Target)
					}
				}
			}
		})
	}
}

// The folders and links come by their paths, each after the folder it is in,
// whatever the list's order: tar makes a link that leads out only at its end,
// and can't do it in a read-only folder that it left before.
func TestFoldersAndLinksComeByTheirPaths(t *testing.T) {
	l := listOf().link("b/x", "../../y").dir("a.b").dir("b").dir("a/c").link("a/l", "z").dir("a").dir(".").
		file("f", "").hard("z", "f").hard("h", "f")
	var got []string
	for _, m := range membersOf(t, layAll(t, l, map[Sum]string{sumOf(""): ""})) {
		got = append(got, m.Path)
	}
	want := []string{"./", "./a/", "./a/c/", "./a/l", "./a.b/", "./b/", "./b/x", "./f", "./z", "./h",
		"./", "./a/", "./a/c/", "./a.b/", "./b/"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// A further name of a link comes with the links, in its own folder; the name
// that comes first is the link, whichever it is in the list.
func TestFurtherNamesOfALinkComeWithTheLinks(t *testing.T) {
	l := listOf().dir(".").dir("m").link("m/link", "../../out").dir("a").hard("a/again", "m/link").dir("z").hard("z/again", "m/link").
		file("f", "").hard("a/f", "f")
	l.list[4].Mtime = 5
	var got []string
	for _, m := range membersOf(t, layAll(t, l, map[Sum]string{sumOf(""): ""})) {
		got = append(got, fmt.Sprintf("%c %s %s", m.Kind, m.Path, m.Target))
		if m.Path == "./a/again" && (m.Mtime != 5 || m.Mode != 0o644) {
			t.Errorf("not its own values: %+v", m)
		}
	}
	want := []string{"d ./ ", "d ./a/ ", "l ./a/again ../../out", "d ./m/ ", "h ./m/link ./a/again", "d ./z/ ",
		"h ./z/again ./a/again", "f ./f ", "h ./a/f ./f", "d ./ ", "d ./a/ ", "d ./m/ ", "d ./z/ "}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// GNU tar makes a link that leads out only at its end, and so each further name
// of it: that has to work in a folder that is read-only by then.
func TestLinkWithASecondNameInAnotherFolderIsUnpacked(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("nothing is read-only for this user")
	}
	for tarName, command := range map[string][]string{"GNU": {"tar", "-xpzf", "-"}, "BusyBox": {"busybox", "tar", "-xpzf", "-"}} {
		t.Run(tarName, func(t *testing.T) {
			if _, err := exec.LookPath(command[0]); err != nil {
				t.Skip(command[0], "isn't here")
			}
			for _, names := range [][2]string{{"a", "z"}, {"z", "a"}} {
				for _, target := range []string{"/nowhere/at/all", "../../out", "file"} {
					for _, mode := range []uint32{0o555, 0o755} {
						what := fmt.Sprintf("%s first, to %s, %o", names[0], target, mode)
						first, second := names[0]+"/link", names[1]+"/again"
						l := listOf().dir(".").dir(names[0]).link(first, target).dir("m").file("m/file", "file").
							dir(names[1]).hard(second, first)
						for i := range l.list {
							l.list[i].Mtime = 1_500_000_000 + int64(i)
						}
						l.list[1].Mode, l.list[5].Mode = mode, mode
						l.list[6].Mtime = l.list[2].Mtime // one inode
						dir := t.TempDir()
						t.Cleanup(func() { (&changing{}).writable(dir) })
						c := exec.Command(command[0], command[1:]...)
						c.Dir, c.Stdin = dir, bytes.NewReader(layAll(t, l, map[Sum]string{sumOf("file"): "file"}))
						if out, err := c.CombinedOutput(); err != nil {
							t.Errorf("%s: %v: %s", what, err, out)
							continue
						}
						one, err := os.Lstat(filepath.Join(dir, first))
						must(t, err)
						two, err := os.Lstat(filepath.Join(dir, second))
						must(t, err)
						if to, err := os.Readlink(filepath.Join(dir, second)); err != nil || to != target || !os.SameFile(one, two) {
							t.Errorf("%s: %q %v, the same: %v", what, to, err, os.SameFile(one, two))
						}
						for _, at := range []int{0, 1, 3, 5} {
							e := l.list[at]
							st, err := os.Lstat(filepath.Join(dir, e.Path))
							must(t, err)
							// where BusyBox unpacks, the host sets the folders right itself
							if tarName == "GNU" && (st.Mode().Perm() != os.FileMode(e.Mode) || st.ModTime().Unix() != e.Mtime) {
								t.Errorf("%s: %s is %v %v", what, e.Path, st.Mode(), st.ModTime().Unix())
							}
						}
					}
				}
			}
		})
	}
}

// A part of single paths has no "." in its list, and its names then no "./".
func TestNamesAreBareWithoutTheFolderItself(t *testing.T) {
	l := listOf().dir("d").file("d/a", "x").link("l", "x").hard("h", "d/a")
	var got []string
	for _, m := range membersOf(t, layAll(t, l, map[Sum]string{sumOf("x"): "x"})) {
		got = append(got, m.Path+">"+m.Target)
	}
	if want := []string{"d/>", "l>x", "d/a>", "h>d/a", "d/>"}; !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}

// zeros gives n zero bytes for any checksum and breaks off.
type zeros struct {
	*memStore
	n int
}

func (z zeros) Read(_ Sum, alive func(), w io.Writer) error {
	if _, err := w.Write(make([]byte, z.n)); err != nil {
		return err
	}
	return errors.New("no more")
}

// A size that the header's 11 digits don't hold: both tars read it. The
// contents break off after the header.
func TestFileOverEightGigabytes(t *testing.T) {
	const size = 8<<30 + 5
	l := listOf().file("big", "")
	l.list[0].Size = size
	m := newMemStore()
	m.put("")
	useStore(t, zeros{m, 1 << 20})
	code, out, back := layCmd(t, newInput().head(testHead()).list(l.gz()))
	if code != exitGivenUp || failedAs(t, back) != "io" {
		t.Fatal(code, back)
	}
	z, err := gzip.NewReader(strings.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	cut, _ := io.ReadAll(z)
	if h, err := tar.NewReader(bytes.NewReader(cut)).Next(); err != nil || h.Size != size {
		t.Fatal(h, err)
	}
	for _, args := range [][]string{{"tar", "-tvf", "-"}, {"busybox", "tar", "-tvf", "-"}} {
		c := exec.Command(args[0], args[1:]...)
		if c.Err != nil {
			t.Log(args[0], "isn't here")
			continue
		}
		c.Stdin = bytes.NewReader(cut)
		if names, _ := c.CombinedOutput(); !strings.Contains(string(names), " 8589934597 ") {
			t.Errorf("%s: %s", args[0], names)
		}
	}
}
