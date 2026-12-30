package main

// The kit for the program's tests: a store in memory, a folder of files in
// memory, a builder for lists, the engine's side of standard input, and a run
// of the whole program.

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// memStore is a Store in memory.
//
//	m := newMemStore()
//	sum := m.put("contents")     // already in the cache
//	m.damage(sum)                // Have says yes, Read says ErrGone, then no
//	m.limit = 100                // bytes; a Write beyond it is ErrFull
//	useStore(t, m)               // "lay" and "fill" through runProgram use it
type memStore struct {
	mu      sync.Mutex
	files   map[Sum][]byte
	damaged map[Sum]bool
	limit   int64 // 0: no limit
	full    bool  // a Write was refused

	// what was asked for
	reads, writes []Sum
	drops         [][]Sum
	finished      int
}

func newMemStore() *memStore {
	return &memStore{files: map[Sum][]byte{}, damaged: map[Sum]bool{}}
}

func sumOf(s string) Sum { return sha256.Sum256([]byte(s)) }

func (m *memStore) put(contents string) Sum {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[sumOf(contents)] = []byte(contents)
	return sumOf(contents)
}

// get is what is kept under sum.
func (m *memStore) get(sum Sum) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.files[sum]
	return string(b), ok
}

func (m *memStore) damage(sum Sum) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.damaged[sum] = true
}

func (m *memStore) used() int64 {
	var n int64
	for _, b := range m.files {
		n += int64(len(b))
	}
	return n
}

func (m *memStore) Have(sums []Sum) ([]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	have := make([]bool, len(sums))
	for i, s := range sums {
		_, have[i] = m.files[s]
	}
	return have, nil
}

func (m *memStore) Read(sum Sum, alive func(), w io.Writer) error {
	m.mu.Lock()
	m.reads = append(m.reads, sum)
	b, ok := m.files[sum]
	if m.damaged[sum] {
		delete(m.files, sum)
		delete(m.damaged, sum)
		ok = false
	}
	m.mu.Unlock()
	if !ok {
		return ErrGone
	}
	alive()
	_, err := w.Write(b)
	return err
}

func (m *memStore) Write(sum Sum, size int64, alive func(), r io.Reader) error {
	alive()
	m.mu.Lock()
	m.writes = append(m.writes, sum)
	_, there := m.files[sum]
	if !there && m.limit > 0 && m.used()+size > m.limit {
		m.full = true
		m.mu.Unlock()
		return errNoRoom
	}
	m.mu.Unlock()
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if int64(len(b)) != size || sha256.Sum256(b) != sum {
		return ErrWrong
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[sum] = b
	return nil
}

func (m *memStore) Drop(keep []Sum, anew bool, alive func()) error {
	m.mu.Lock()
	m.drops = append(m.drops, slices.Clone(keep))
	maps.DeleteFunc(m.files, func(s Sum, _ []byte) bool { return !slices.Contains(keep, s) })
	m.mu.Unlock()
	alive()
	return nil
}

func (m *memStore) Finish(alive func()) (Use, error) {
	alive()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finished++
	use := Use{Used: m.used(), Agents: 1, Kept: true}
	if m.full {
		use.Kept, use.Why = false, "no-room"
	}
	return use, nil
}

var _ Store = (*memStore)(nil)

// useStore makes "lay" and "fill" use s for the length of the test.
func useStore(t *testing.T, s Store) {
	old := storeFor
	storeFor = func(*run, Head, func()) (Store, error) { return s, nil }
	t.Cleanup(func() { storeFor = old })
}

// memFiles is an agent's folder in memory.
type memFiles struct {
	mu    sync.Mutex
	files map[string][]byte
	limit int64 // 0: no limit; a put beyond it is ErrFull
	marks int
}

func newMemFiles() *memFiles { return &memFiles{files: map[string][]byte{}} }

func (m *memFiles) put(name string, data []byte, alive func()) error {
	alive()
	m.mu.Lock()
	defer m.mu.Unlock()
	n := int64(len(data))
	for other, b := range m.files {
		if other != name {
			n += int64(len(b))
		}
	}
	if m.limit > 0 && n > m.limit {
		return errNoRoom
	}
	m.files[name] = bytes.Clone(data)
	return nil
}

func (m *memFiles) read(name string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.files[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return bytes.Clone(b), nil
}

func (m *memFiles) names() ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.files)), nil
}

func (m *memFiles) remove(name string, alive func()) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, name)
	return nil
}

// taken counts each file as its size in whole blocks of 4 KiB.
func (m *memFiles) taken() (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for _, b := range m.files {
		n += (int64(len(b)) + 4095) &^ 4095
	}
	return n, nil
}

func (m *memFiles) markUsed(alive func()) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.marks++
	return nil
}

func (m *memFiles) clear(alive func()) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.files)
	return nil
}

var _ agentFiles = (*memFiles)(nil)

// listOf builds a List; each method adds an entry with the usual mode, time and
// owner, and change what differs in the List afterwards:
//
//	l := listOf().dir("d").file("d/a", "text").link("l", "d/a").hard("h", "d/a").other("p")
//	l.list[1].Mtime = -5
//	stdin := newInput().head(testHead()).list(l.gz())
type listBuilder struct{ list List }

func listOf() *listBuilder { return &listBuilder{} }

func (b *listBuilder) add(kind byte, path string, mode uint32) *Entry {
	b.list = append(b.list, Entry{Kind: kind, Path: path, Mode: mode, Mtime: 1_700_000_000,
		UID: 1000, GID: 1000, User: "agent", Group: "agents"})
	return &b.list[len(b.list)-1]
}

func (b *listBuilder) dir(path string) *listBuilder { b.add('d', path, 0o755); return b }

func (b *listBuilder) file(path, contents string) *listBuilder {
	e := b.add('f', path, 0o644)
	e.Size, e.Sum = int64(len(contents)), sumOf(contents)
	return b
}

func (b *listBuilder) link(path, target string) *listBuilder {
	b.add('l', path, 0o777).Target = target
	return b
}

func (b *listBuilder) hard(path, first string) *listBuilder {
	b.add('h', path, 0o644).Target = first
	return b
}

func (b *listBuilder) other(path string) *listBuilder { b.add('o', path, 0o600); return b }

// fields is the list before it is packed.
func (b *listBuilder) fields() []byte {
	var out bytes.Buffer
	field := func(s ...string) {
		for _, f := range s {
			out.WriteString(f)
			out.WriteByte(0)
		}
	}
	num := func(n int64) string { return strconv.FormatInt(n, 10) }
	field("1")
	for _, e := range b.list {
		sum := ""
		if e.Kind == 'f' {
			sum = fmt.Sprintf("%x", e.Sum)
		}
		field(string(e.Kind), num(int64(e.Mode)), num(e.Size), num(e.Mtime), num(e.UID), num(e.GID),
			e.User, e.Group, e.Path, e.Target, sum)
	}
	field("end", num(int64(len(b.list))))
	return out.Bytes()
}

// gz is the list as it is sent.
func (b *listBuilder) gz() []byte { return gzipOf(b.fields()) }

func gzipOf(data []byte) []byte {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	w.Write(data)
	w.Close()
	return out.Bytes()
}

// input is what the engine puts on standard input.
type input struct{ bytes.Buffer }

func newInput() *input { return &input{} }

// frame appends one frame, as it is.
func (in *input) frame(typ byte, payload []byte) *input {
	in.WriteByte(typ)
	in.Write(binary.BigEndian.AppendUint32(nil, uint32(len(payload))))
	in.Write(payload)
	return in
}

// head appends the head: a map (testHead) or any other value for JSON.
func (in *input) head(head any) *input {
	b, err := json.Marshal(head)
	if err != nil {
		panic(err)
	}
	return in.frame(frameHead, b)
}

func (in *input) pieces(typ, end byte, data []byte) *input {
	for piece := range slices.Chunk(data, maxFrame) {
		in.frame(typ, piece)
	}
	return in.frame(end, nil)
}

// list appends a list's pieces and its end.
func (in *input) list(gz []byte) *input { return in.pieces(frameList, frameListEnd, gz) }

// given appends what was asked for (a gzip tar) and its end.
func (in *input) given(targz []byte) *input { return in.pieces(frameGiven, frameGivenEnd, targz) }

var (
	testAgent = strings.Repeat("a1", 16)
	testCache = strings.Repeat("c4", 16)
	testKey   = []byte("0123456789abcdefghijklmnopqrstuv")
)

// testHead is the head of a "lay", "fill" or "keep"; change what differs.
func testHead() map[string]any {
	return map[string]any{
		"v": 1, "agent": testAgent, "key": testKey, "limit": nil, "most": nil,
		"size": 1000, "free": 0, "need": 0, "for": "", "spare_own": false, "living": nil,
	}
}

// testCacheDir is a cache folder of the test's own; it isn't made yet.
func testCacheDir(t testing.TB) string {
	return filepath.Join(t.TempDir(), "optio-save-cache", testCache)
}

// runCmd runs the whole program: its exit code, standard output and
// descriptor 4.
func runCmd(stdin io.Reader, args ...string) (code int, stdout, back string) {
	var o, b, e bytes.Buffer
	code = runProgram(args, stdin, &o, &b, &e)
	return code, o.String(), b.String()
}

// What the kit's store promises, as Store does.
func TestMemStore(t *testing.T) {
	m := newMemStore()
	a, b := m.put("aaaa"), sumOf("bbbb")
	lives := 0
	alive := func() { lives++ }
	var out bytes.Buffer
	if have, _ := m.Have([]Sum{a, b}); !have[0] || have[1] {
		t.Fatal(have)
	}
	if err := m.Read(a, alive, &out); err != nil || out.String() != "aaaa" || lives != 1 {
		t.Fatal(err, lives)
	}
	if err := m.Write(b, 4, alive, strings.NewReader("cccc")); !errors.Is(err, ErrWrong) {
		t.Fatal(err)
	}
	m.limit = 6
	if err := m.Write(b, 4, alive, strings.NewReader("bbbb")); !errors.Is(err, ErrFull) {
		t.Fatal(err)
	}
	m.limit = 0
	if err := m.Write(b, 4, alive, strings.NewReader("bbbb")); err != nil {
		t.Fatal(err)
	}
	m.damage(a)
	if have, _ := m.Have([]Sum{a}); !have[0] {
		t.Fatal("damaged, but not yet seen")
	}
	out.Reset()
	if err := m.Read(a, alive, &out); !errors.Is(err, ErrGone) || out.Len() != 0 {
		t.Fatal(err)
	}
	if err := m.Drop(nil, true, alive); err != nil || lives != 5 {
		t.Fatal(err, lives)
	}
	if use, _ := m.Finish(alive); use.Used != 0 || use.Kept || use.Why != "no-room" {
		t.Fatal(use)
	}
	if lives != 6 {
		t.Fatal("alive calls:", lives)
	}
}

func TestMemFiles(t *testing.T) {
	m := newMemFiles()
	m.limit = 5000
	lives := 0
	alive := func() { lives++ }
	if err := m.put("index", []byte("x"), alive); err != nil {
		t.Fatal(err)
	}
	if err := m.put("p-1", make([]byte, 4097), alive); err != nil {
		t.Fatal(err)
	}
	if err := m.put("p-2", make([]byte, 4097), alive); !errors.Is(err, ErrFull) || errors.Is(err, errDiskFull) || lives != 3 {
		t.Fatal(err, lives)
	}
	if n, err := m.taken(); err != nil || n != 3*4096 {
		t.Fatal(n, err)
	}
	if !errors.Is(errDiskFull, ErrFull) || errors.Is(errDiskFull, errNoRoom) {
		t.Fatal("the two kinds of full")
	}
}
