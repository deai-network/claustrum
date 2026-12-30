package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"golang.org/x/sys/unix"
)

// tree makes files below a folder of the test's own.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, contents := range files {
		put(t, filepath.Join(dir, name), contents)
	}
	return dir
}

func put(t *testing.T, name, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type filled struct {
	code   int
	output string
	end    fillEnd
}

// fill runs "fill" on folder with one list for each part; an empty name in at
// is the folder itself, "-" a member that sleeps.
func fill(t *testing.T, s Store, folder string, at []string, lists ...*listBuilder) filled {
	t.Helper()
	useStore(t, s)
	head := testHead()
	parts := []map[string]any{}
	for _, a := range at {
		if a == "-" {
			parts = append(parts, map[string]any{"at": nil})
		} else {
			parts = append(parts, map[string]any{"at": a})
		}
	}
	head["parts"] = parts
	in := newInput().head(head)
	for _, l := range lists {
		in.list(l.gz())
	}
	code, out, _ := runCmd(in, "fill", "--cache", testCacheDir(t), "--folder", folder)
	var line struct {
		End fillEnd `json:"end"`
	}
	if code == exitDone {
		must(t, json.Unmarshal([]byte(out), &line))
	}
	return filled{code, out, line.End}
}

// one is "fill" of a single part at the folder itself.
func fillOne(t *testing.T, s Store, folder string, l *listBuilder) filled {
	t.Helper()
	return fill(t, s, folder, []string{""}, l)
}

func holds(m *memStore, contents string) bool {
	got, ok := m.get(sumOf(contents))
	return ok && got == contents
}

func TestOnlyMissingFilesAreRead(t *testing.T) {
	dir := tree(t, map[string]string{"old": "there already", "d/new": "new contents", "d/twin": "new contents", "empty": ""})
	m := newMemStore()
	m.put("there already")
	got := fillOne(t, m, dir, listOf().dir(".").file("old", "there already").dir("d").file("d/new", "new contents").
		file("d/twin", "new contents").file("empty", "").link("l", "old").hard("h", "old").other("p"))
	if got.code != exitDone {
		t.Fatal(got)
	}
	if want := []Sum{sumOf("new contents"), sumOf("")}; !slices.Equal(m.writes, want) {
		t.Error("written:", len(m.writes))
	}
	if !holds(m, "new contents") || !holds(m, "") || len(m.reads) != 0 {
		t.Error("not kept")
	}
	want := `{"end":{"read_bytes":12,"thrown":0,"used":25,"agents":1,"kept":true,"why":""}}` + "\n"
	if got.output != want {
		t.Errorf("%q", got.output)
	}
}

func TestSleepingMembersContentsStay(t *testing.T) {
	dir := tree(t, map[string]string{"a/f": "awake", "f": "must not be read"})
	m := newMemStore()
	m.put("asleep")
	m.put("of no list")
	got := fill(t, m, dir, []string{"a", "-"}, listOf().file("f", "awake"),
		listOf().file("x", "asleep").file("f", "must not be read"))
	if got.code != exitDone || !holds(m, "asleep") || !holds(m, "awake") {
		t.Fatal(got)
	}
	if holds(m, "of no list") || holds(m, "must not be read") {
		t.Error("kept what no list names, or read for a member that sleeps")
	}
}

func TestSeveralPartsAreOneFinish(t *testing.T) {
	dir := tree(t, map[string]string{"one/f": "first", "two/deep/f": "second", "f": "third"})
	m := newMemStore()
	got := fill(t, m, dir, []string{"one", "two/deep", ""},
		listOf().file("f", "first"), listOf().file("f", "second"), listOf().file("./f", "third"))
	if got.code != exitDone || got.end.ReadBytes != 16 {
		t.Fatal(got)
	}
	if m.finished != 1 || len(m.drops) != 1 || len(m.drops[0]) != 3 {
		t.Error("finished", m.finished, "drops", len(m.drops))
	}
	if !holds(m, "first") || !holds(m, "second") || !holds(m, "third") {
		t.Error("not kept")
	}
}

func TestLinkInAnyStepIsNotFollowed(t *testing.T) {
	// what the links point at has the listed contents: only not following
	// keeps them out
	outside := tree(t, map[string]string{"f": "outside"})
	dir := t.TempDir()
	must(t, os.Symlink(filepath.Join(outside, "f"), filepath.Join(dir, "file")))
	must(t, os.Symlink(outside, filepath.Join(dir, "above")))
	m := newMemStore()
	got := fill(t, m, dir, []string{"", "above"},
		listOf().file("file", "outside").file("above/f", "outside"), listOf().file("f", "outside"))
	if got.code != exitDone || len(m.writes) != 0 || got.end.ReadBytes != 0 {
		t.Fatal("followed a link:", got)
	}

	// exchanged between two opens
	for _, swapped := range []string{"above", "f"} {
		dir := tree(t, map[string]string{"above/f": "outside"})
		target, victim := outside, filepath.Join(dir, "above")
		if swapped == "f" {
			target, victim = filepath.Join(outside, "f"), filepath.Join(dir, "above", "f")
		}
		done := false
		onOpen(t, func(name string) {
			if name == swapped && !done {
				done = true
				must(t, os.Rename(victim, victim+".was"))
				must(t, os.Symlink(target, victim))
			}
		})
		m := newMemStore()
		got := fillOne(t, m, dir, listOf().file("above/f", "outside"))
		if got.code != exitDone || !done || len(m.writes) != 0 {
			t.Error(swapped, "exchanged:", done, got)
		}
	}
}

// onOpen calls f before each step of opening a file, for the length of the test.
func onOpen(t *testing.T, f func(name string)) {
	old := opening
	opening = f
	t.Cleanup(func() { opening = old })
}

func TestPipeOrDeviceDoesNotHang(t *testing.T) {
	dir := tree(t, map[string]string{"after": "after"})
	must(t, unix.Mkfifo(filepath.Join(dir, "pipe"), 0o600))
	must(t, os.Mkdir(filepath.Join(dir, "folder"), 0o700))
	m := newMemStore()
	// of size 0, so that the size alone doesn't refuse them
	got := fillOne(t, m, dir, listOf().file("pipe", "").file("folder", "").file("after", "after"))
	if got.code != exitDone || !slices.Equal(m.writes, []Sum{sumOf("after")}) {
		t.Fatal(got, len(m.writes))
	}
	m = newMemStore()
	got = fillOne(t, m, "/dev", listOf().file("null", "").file("zero", ""))
	if got.code != exitDone || len(m.writes) != 0 {
		t.Fatal("a device:", got)
	}
}

func TestFileThatChangedIsNotTaken(t *testing.T) {
	dir := tree(t, map[string]string{"grown": "1234567", "other": "abcd", "after": "after"})
	m := newMemStore()
	got := fillOne(t, m, dir, listOf().file("grown", "12345").file("other", "wxyz").
		file("gone", "gone").file("no/folder", "x").file("after", "after"))
	if got.code != exitDone || !holds(m, "after") || m.used() != 5 {
		t.Fatal(got, m.used())
	}
	// another size is not even read
	if slices.Contains(m.writes, sumOf("12345")) {
		t.Error("a file of another size was given to the store")
	}
}

// shortStore cuts the file off while the store reads it.
type shortStore struct {
	*memStore
	cut func()
}

func (s shortStore) Write(sum Sum, size int64, alive func(), r io.Reader) error {
	s.cut()
	return s.memStore.Write(sum, size, alive, r)
}

func TestFileThatShrinksWhileReadIsNotTaken(t *testing.T) {
	dir := tree(t, map[string]string{"f": "123456"})
	m := newMemStore()
	got := fillOne(t, shortStore{m, func() { must(t, os.Truncate(filepath.Join(dir, "f"), 2)) }},
		dir, listOf().file("f", "123456"))
	if got.code != exitDone || m.used() != 0 || got.end.ReadBytes != 2 {
		t.Fatal(got)
	}
}

func TestNoRoomEndsTheReading(t *testing.T) {
	dir := tree(t, map[string]string{"a": "aaaa", "b": "bbbbbbbb", "c": "cc"})
	m := newMemStore()
	m.limit = 6
	got := fillOne(t, m, dir, listOf().file("a", "aaaa").file("b", "bbbbbbbb").file("c", "cc"))
	if got.code != exitDone || got.end.Kept || got.end.Why != "no-room" {
		t.Fatal(got)
	}
	if len(m.writes) != 2 || !holds(m, "aaaa") || m.finished != 1 {
		t.Error("went on after no room, or lost what was stored:", len(m.writes))
	}
}

// The store's ErrFull comes wrapped, and either kind is no failure of "fill".
func TestBothKindsOfFullEndTheReading(t *testing.T) {
	dir := tree(t, map[string]string{"a": "aaaa", "b": "bb"})
	for _, full := range []error{errNoRoom, errDiskFull} {
		s := &fullStore{memStore: newMemStore(), err: full}
		got := fillOne(t, s, dir, listOf().file("a", "aaaa").file("b", "bb"))
		if got.code != exitDone || s.asked != 1 || s.finished != 1 {
			t.Error(full, got, s.asked)
		}
	}
}

type fullStore struct {
	*memStore
	err   error
	asked int
}

func (s *fullStore) Write(Sum, int64, func(), io.Reader) error {
	s.asked++
	return s.err
}

// What no list names goes first: the old contents make room for the new ones.
func TestRewrittenAgentFits(t *testing.T) {
	const mb = 1 << 20
	old, stays := strings.Repeat("o", 5*mb), strings.Repeat("s", mb)
	new := strings.Repeat("n", 5*mb)
	dir := tree(t, map[string]string{"rewritten": new, "stays": stays})
	m := newMemStore()
	m.limit = 10 * mb
	m.put(old)
	m.put(stays)
	got := fillOne(t, m, dir, listOf().file("rewritten", new).file("stays", stays))
	if got.code != exitDone || !got.end.Kept || !holds(m, new) || !holds(m, stays) || m.used() != 6*mb {
		t.Fatal(got.code, got.end, m.used())
	}
}

func TestListPathOutOfTheFolderIsRefused(t *testing.T) {
	root := tree(t, map[string]string{"secret": "secret", "in/f": "f"})
	dir := filepath.Join(root, "in")
	for _, bad := range []string{"/etc/hostname", filepath.Join(root, "secret"), "../secret", "a/../../secret", ".."} {
		for _, at := range []string{"", "-"} {
			m := newMemStore()
			m.put("of no list")
			got := fill(t, m, dir, []string{"", at}, listOf().file("f", "f"), listOf().file(bad, "secret"))
			if got.code != exitGivenUp || !strings.Contains(got.output, `"code":"bad-input"`) {
				t.Error(bad, got)
			}
			if len(m.writes) != 0 || len(m.drops) != 0 {
				t.Error(bad, "the store was changed")
			}
		}
	}
}

func TestMissingListOrFolderChangesNothing(t *testing.T) {
	m := newMemStore()
	m.put("kept")
	got := fill(t, m, t.TempDir(), []string{"", ""}, listOf())
	if got.code != exitGivenUp || !strings.Contains(got.output, `"code":"bad-input"`) || len(m.drops) != 0 {
		t.Error("a list short:", got)
	}
	got = fill(t, m, filepath.Join(t.TempDir(), "nothing"), []string{""}, listOf())
	if got.code != exitGivenUp || !strings.Contains(got.output, `"code":"io"`) || len(m.drops) != 0 {
		t.Error("no folder:", got)
	}
	if strings.Contains(got.output, "nothing") {
		t.Error("names the path:", got.output)
	}
}

// brokenStore fails in one of its calls.
type brokenStore struct {
	*memStore
	at string
}

var errBroken = errors.New("broken")

func (s brokenStore) fail(at string) error {
	if s.at == at {
		return errBroken
	}
	return nil
}

func (s brokenStore) Have(sums []Sum) ([]bool, error) {
	if err := s.fail("have"); err != nil {
		return nil, err
	}
	return s.memStore.Have(sums)
}

func (s brokenStore) Write(sum Sum, size int64, alive func(), r io.Reader) error {
	if err := s.fail("write"); err != nil {
		return err
	}
	return s.memStore.Write(sum, size, alive, r)
}

func (s brokenStore) Drop(keep []Sum, anew bool, alive func()) error {
	if err := s.fail("drop"); err != nil {
		return err
	}
	return s.memStore.Drop(keep, anew, alive)
}

func (s brokenStore) Finish(alive func()) (Use, error) {
	if err := s.fail("finish"); err != nil {
		return Use{}, err
	}
	return s.memStore.Finish(alive)
}

func TestStoreThatFailsFailsTheFill(t *testing.T) {
	dir := tree(t, map[string]string{"f": "f"})
	for _, at := range []string{"have", "write", "drop", "finish"} {
		got := fillOne(t, brokenStore{newMemStore(), at}, dir, listOf().file("f", "f"))
		if got.code != exitGivenUp || !strings.HasPrefix(got.output, `{"failed":`) {
			t.Error(at, got)
		}
	}
}

// A file that cannot be read on is a file that ended: the store then finds it
// wrong and goes on, whatever it does with an error of its reader.
func TestReadErrorIsAnEndOfTheFile(t *testing.T) {
	var n int64
	c := &counted{io.MultiReader(strings.NewReader("abc"), iotest.ErrReader(errBroken)), &n}
	got, err := io.ReadAll(c)
	if err != nil || string(got) != "abc" || n != 3 {
		t.Fatal(string(got), n, err)
	}
}
