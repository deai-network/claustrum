package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// countedFiles is memFiles that counts what is put.
type countedFiles struct {
	*memFiles
	bytes, indexPuts int
	full             error // what a put gives beyond the limit, when not ErrFull
}

func newCountedFiles() *countedFiles { return &countedFiles{memFiles: newMemFiles()} }

func (c *countedFiles) put(name string, data []byte, alive func()) error {
	err := c.memFiles.put(name, data, alive)
	if err == nil {
		c.bytes += len(data)
		if name == indexName {
			c.indexPuts++
		}
	} else if c.full != nil {
		return c.full
	}
	return err
}

func (c *countedFiles) packs() (names []string, size int) {
	for n, b := range c.files {
		if strings.HasPrefix(n, "p-") {
			names = append(names, n)
			size += len(b)
		}
	}
	slices.Sort(names)
	return
}

// noise is n bytes that don't pack; the same for the same seed.
func noise(seed uint64, n int) []byte {
	var key [32]byte
	key[0], key[1], key[2] = byte(seed), byte(seed>>8), byte(seed>>16)
	b := make([]byte, n)
	rand.NewChaCha8(key).Read(b)
	return b
}

func testStore(t *testing.T, files agentFiles, size int64) *packStore {
	t.Helper()
	s, err := newStore(files, testCache, testAgent, testKey, size, nobody)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func write(t *testing.T, s Store, b []byte) Sum {
	t.Helper()
	sum := Sum(sha256.Sum256(b))
	if err := s.Write(sum, int64(len(b)), nobody, bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	return sum
}

func finish(t *testing.T, s Store) Use {
	t.Helper()
	use, err := s.Finish(nobody)
	if err != nil {
		t.Fatal(err)
	}
	return use
}

func wantRead(t *testing.T, s Store, sum Sum, want []byte) {
	t.Helper()
	var out bytes.Buffer
	if err := s.Read(sum, nobody, &out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("read %d bytes, not the %d written", out.Len(), len(want))
	}
}

func have(t *testing.T, s Store, sum Sum) bool {
	t.Helper()
	h, err := s.Have([]Sum{sum})
	if err != nil {
		t.Fatal(err)
	}
	return h[0]
}

func TestWriteThenRead(t *testing.T) {
	for _, n := range []int{0, 1, packSize, packSize + 1, 100 << 20} {
		files := newCountedFiles()
		s := testStore(t, files, int64(n)+1)
		b := noise(uint64(n), n)
		sum := write(t, s, b)
		if !have(t, s, sum) {
			t.Fatal(n, "not there")
		}
		wantRead(t, s, sum, b) // before the end of the session
		if !finish(t, s).Kept {
			t.Fatal(n, "not kept")
		}
		again := testStore(t, files, int64(n)+1)
		if !have(t, again, sum) {
			t.Fatal(n, "not there in the next session")
		}
		lives := 0
		var out bytes.Buffer
		if err := again.Read(sum, func() { lives++ }, &out); err != nil || !bytes.Equal(out.Bytes(), b) {
			t.Fatal(n, err)
		}
		if n > 0 && lives == 0 {
			t.Fatal(n, "no sign of life")
		}
	}
}

func TestGrownFileWritesOnlyItsEnd(t *testing.T) {
	files := newCountedFiles()
	old := noise(1, 3*packSize+1000)
	s := testStore(t, files, 20<<20)
	write(t, s, old)
	finish(t, s)

	files.bytes = 0
	grown := append(slices.Clone(old), noise(2, 50_000)...)
	s = testStore(t, files, 20<<20)
	sum := write(t, s, grown)
	finish(t, s)
	if files.bytes > packSize+50_000 {
		t.Fatal("wrote", files.bytes)
	}
	wantRead(t, testStore(t, files, 20<<20), sum, grown)
}

func TestSmallFilesShareAPack(t *testing.T) {
	files := newCountedFiles()
	s := testStore(t, files, 1<<20)
	var sums []Sum
	for i := range 100 {
		sums = append(sums, write(t, s, noise(uint64(i), 1000)))
	}
	finish(t, s)
	if names, _ := files.packs(); len(names) != 1 {
		t.Fatal(len(names), "packs")
	}
	s = testStore(t, files, 1<<20)
	for i, sum := range sums {
		wantRead(t, s, sum, noise(uint64(i), 1000))
	}
}

func TestSameContentsOnce(t *testing.T) {
	files := newCountedFiles()
	s := testStore(t, files, 20<<20)
	b := noise(1, packSize+500)
	write(t, s, b)
	finish(t, s)
	files.bytes = 0
	s = testStore(t, files, 20<<20)
	write(t, s, b)
	write(t, s, b[:packSize]) // another file whose only piece is there
	write(t, s, b[packSize:])
	finish(t, s)
	if names, _ := files.packs(); len(names) != 2 || files.bytes > 2000 {
		t.Fatal(len(names), "packs,", files.bytes, "bytes")
	}
}

func TestDamagedPackIsGoneBeforeTheFirstByte(t *testing.T) {
	files := newCountedFiles()
	s := testStore(t, files, 100<<20)
	b := noise(1, 10*packSize) // more packs than stay in memory
	sum := write(t, s, b)
	small := write(t, s, []byte("small"))
	finish(t, s)

	s = testStore(t, files, 100<<20)
	var last string
	for _, p := range s.files[sum] {
		last = s.pieces[p].pack
	}
	files.files[last][100] ^= 1
	var out bytes.Buffer
	if err := s.Read(sum, nobody, &out); !errors.Is(err, ErrGone) || out.Len() != 0 {
		t.Fatal(err, out.Len())
	}
	if have(t, s, sum) || !have(t, s, small) {
		t.Fatal("what is there after it")
	}
	if _, ok := files.files[last]; ok {
		t.Fatal("the damaged pack stays")
	}
	finish(t, s)
	if have(t, testStore(t, files, 100<<20), sum) {
		t.Fatal("there again")
	}
}

func TestDamagedIndexIsAnEmptyCache(t *testing.T) {
	files := newCountedFiles()
	s := testStore(t, files, 1<<20)
	sum := write(t, s, []byte("contents"))
	finish(t, s)
	files.files[indexName][50] ^= 1
	s = testStore(t, files, 1<<20)
	if have(t, s, sum) {
		t.Fatal("there")
	}
	if names, _ := files.packs(); len(names) != 0 {
		t.Fatal("packs that no index names stay")
	}
	write(t, s, []byte("contents"))
	finish(t, s)
	wantRead(t, testStore(t, files, 1<<20), sum, []byte("contents"))
}

func TestWrongContentsAreNotKept(t *testing.T) {
	files := newCountedFiles()
	s := testStore(t, files, 20<<20)
	there := write(t, s, []byte("there"))
	b := noise(1, 2*packSize+10)
	for name, c := range map[string]struct {
		sum  Sum
		size int
		give []byte
	}{
		"another":           {sumOf("x"), len(b), b},
		"too short":         {sha256.Sum256(b), len(b), b[:packSize+5]},
		"too long":          {sha256.Sum256(b), len(b), append(slices.Clone(b), 0)},
		"another, was kept": {there, 5, []byte("THERE")},
	} {
		if err := s.Write(c.sum, int64(c.size), nobody, bytes.NewReader(c.give)); !errors.Is(err, ErrWrong) {
			t.Fatal(name, err)
		}
	}
	if have(t, s, sha256.Sum256(b)) || have(t, s, sumOf("x")) || !have(t, s, there) {
		t.Fatal("what is there")
	}
	broken := errors.New("broken")
	if err := s.Write(sumOf("y"), 9, nobody, io.MultiReader(strings.NewReader("y"), failingReader{broken})); !errors.Is(err, broken) {
		t.Fatal(err)
	}
	finish(t, s)
	if names, size := files.packs(); len(names) != 1 || size > 1000 {
		t.Fatal(len(names), "packs of", size)
	}
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestDropRemovesWhatIsNotNamed(t *testing.T) {
	files := newCountedFiles()
	s := testStore(t, files, 20<<20)
	big := write(t, s, noise(1, packSize))
	a := write(t, s, []byte("aaaa"))
	b := write(t, s, []byte("bbbb")) // in a's pack
	finish(t, s)

	s = testStore(t, files, 20<<20)
	lives := 0
	if err := s.Drop([]Sum{a, sumOf("never written")}, true, func() { lives++ }); err != nil {
		t.Fatal(err)
	}
	if !have(t, s, a) || have(t, s, b) || have(t, s, big) {
		t.Fatal("what is there")
	}
	if names, size := files.packs(); len(names) != 1 || size > 1000 || lives == 0 {
		t.Fatal(len(names), "packs of", size, lives)
	}
	// without a Finish: a kill after a Drop leaves a good index
	s = testStore(t, files, 20<<20)
	if !have(t, s, a) || have(t, s, big) {
		t.Fatal("the index after Drop")
	}
}

// smallFloor makes the dead parts that are borne small, for the test.
func smallFloor(t *testing.T, n int64) {
	old := deadFloor
	deadFloor = n
	t.Cleanup(func() { deadFloor = old })
}

func TestDeadPartsNeverPushOthersOut(t *testing.T) {
	const size, floor = 4 << 20, 1 << 20
	smallFloor(t, floor)
	// the cap is the disk's: size + size/2 + the floor
	agents := []*countedFiles{newCountedFiles(), newCountedFiles()}
	for _, f := range agents {
		f.limit = size + size/2 + floor
	}
	fresh := 0
	for round := range 30 {
		for n, files := range agents {
			s := testStore(t, files, size)
			// 16 files of 256 KiB; each round two are rewritten
			var keep []Sum
			var contents [][]byte
			for i := range 16 {
				version := 0
				for r := 1; r <= round; r++ {
					if (r*2)%16 == i || (r*2+1)%16 == i {
						version = r
					}
				}
				b := noise(uint64(n*10000+version*100+i), 256<<10)
				contents = append(contents, b)
				keep = append(keep, sha256.Sum256(b))
			}
			if err := s.Drop(keep, true, nobody); err != nil {
				t.Fatal(err)
			}
			if _, packed := files.packs(); packed > size+size/4+floor {
				t.Fatal("round", round, "dead parts:", packed)
			} else if packed == 0 && round > 0 {
				fresh++
			}
			for _, b := range contents {
				write(t, s, b)
			}
			if use := finish(t, s); !use.Kept {
				t.Fatal("round", round, "agent", n, use.Why)
			}
		}
	}
	if fresh == 0 {
		t.Fatal("never filled anew: the test tries nothing")
	}
}

func TestSizeALittleTooSmallDoesNotLoop(t *testing.T) {
	files := newCountedFiles()
	files.limit = 10_000_000 // the cache's size: it caps the agent
	var contents [][]byte
	var keep []Sum
	for i := range 102 { // 10.2 MB
		b := noise(uint64(i), 100_000)
		contents = append(contents, b)
		keep = append(keep, sha256.Sum256(b))
	}
	var stored int
	for round := range 3 {
		s := testStore(t, files, 9_800_000)
		if err := s.Drop(keep, true, nobody); err != nil {
			t.Fatal(err)
		}
		full := false
		for _, b := range contents {
			err := s.Write(sha256.Sum256(b), int64(len(b)), nobody, bytes.NewReader(b))
			if errors.Is(err, ErrFull) {
				full = true
			} else if err != nil {
				t.Fatal(err)
			}
		}
		use := finish(t, s)
		if use.Kept || use.Why != "no-room" {
			t.Fatal(round, full, use)
		}
		h, _ := testStore(t, files, 9_800_000).Have(keep)
		n := 0
		for _, ok := range h {
			if ok {
				n++
			}
		}
		if n < 40 || n < stored {
			t.Fatal("round", round, "kept", n, "after", stored)
		}
		stored = n
	}
}

func TestIndexThatFindsNoRoomTakesTheNewestPack(t *testing.T) {
	files := newCountedFiles()
	s := testStore(t, files, 20<<20)
	a := write(t, s, noise(1, packSize))
	b := write(t, s, noise(2, packSize))
	if err := s.flush(); err != nil {
		t.Fatal(err)
	}
	_, packed := files.packs()
	files.limit = int64(packed) + 10
	if use := finish(t, s); use.Kept || use.Why != "no-room" {
		t.Fatal(use)
	}
	s = testStore(t, files, 20<<20)
	if !have(t, s, a) || have(t, s, b) {
		t.Fatal("what is there")
	}
}

func TestFullDiskIsSaidAsSuch(t *testing.T) {
	files := newCountedFiles()
	files.limit, files.full = 100, errDiskFull
	s := testStore(t, files, 20<<20)
	write(t, s, noise(1, 1000))
	if use := finish(t, s); use.Kept || use.Why != "disk-full" {
		t.Fatal(use)
	}
}

func TestLeftoversOfAKillGo(t *testing.T) {
	files := newCountedFiles()
	s := testStore(t, files, 20<<20)
	a := write(t, s, []byte("aaaa"))
	finish(t, s)
	// killed: a full pack written, the index not yet
	s = testStore(t, files, 20<<20)
	b := write(t, s, noise(1, packSize))
	if err := s.flush(); err != nil {
		t.Fatal(err)
	}
	files.files["n-0123456789abcdef0123456789abcdef"] = []byte("half")
	s = testStore(t, files, 20<<20)
	if !have(t, s, a) || have(t, s, b) {
		t.Fatal("what is there")
	}
	names, _ := files.names()
	if len(names) != 2 {
		t.Fatal(names)
	}
}

func TestIndexIsKeptEvery64Packs(t *testing.T) {
	if indexEvery != 64 {
		t.Fatal(indexEvery)
	}
	swap(t, &indexEvery, 4) // 64 would be 256 MiB in memory
	files := newCountedFiles()
	s := testStore(t, files, 1<<30)
	b := noise(1, packSize)
	var sums []Sum
	for i := range 10 {
		b[0], b[1] = byte(i), 1
		sums = append(sums, write(t, s, b))
	}
	// no Finish: as after a kill
	// (up to 4 of the 10 packs are still on their way)
	if files.indexPuts != 1 {
		t.Fatal(files.indexPuts, "indexes")
	}
	h, _ := testStore(t, files, 1<<30).Have(sums)
	if !h[0] || !h[3] || h[9] {
		t.Fatal(h)
	}
}

// fakeDisk stands in for the disk under openStore.
func fakeDisk(t *testing.T, files agentFiles, room Use, err error) (closed *int) {
	old := storeDisk
	closed = new(int)
	storeDisk = func(string, Head, func()) (*agentStore, error) {
		if err != nil {
			return nil, err
		}
		return &agentStore{files: files, cache: testCache, room: room,
			use:   func(func()) (Use, error) { return Use{Used: 7, Agents: 3, Kept: true}, nil },
			close: func() { *closed++ }}, nil
	}
	t.Cleanup(func() { storeDisk = old })
	return closed
}

func TestStoreOnTheDisk(t *testing.T) {
	h := Head{Agent: testAgent, Key: testKey, Size: 1 << 20}
	files := newCountedFiles()
	closed := fakeDisk(t, files, Use{Kept: true}, nil)
	s, err := openStore("", h, nobody)
	if err != nil {
		t.Fatal(err)
	}
	sum := write(t, s, []byte("contents"))
	if use := finish(t, s); use != (Use{Used: 7, Agents: 3, Kept: true}) || *closed != 1 || files.marks == 0 {
		t.Fatal(use, *closed, files.marks)
	}

	// no room under what the cache may take now: what is there stays, nothing new
	fakeDisk(t, files, Use{Why: "no-room"}, nil)
	s, _ = openStore("", h, nobody)
	if !have(t, s, sum) {
		t.Fatal("gone")
	}
	write(t, s, []byte("contents"))
	if err := s.Write(sumOf("new"), 3, nobody, strings.NewReader("new")); !errors.Is(err, ErrFull) {
		t.Fatal(err)
	}
	if use := finish(t, s); use.Kept || use.Why != "no-room" {
		t.Fatal(use)
	}

	// larger than the cache: its contents go whole
	fakeDisk(t, files, Use{Why: "too-large"}, nil)
	s, _ = openStore("", h, nobody)
	if have(t, s, sum) || len(files.files) != 0 {
		t.Fatal("stays", len(files.files))
	}
	if use := finish(t, s); use.Kept || use.Why != "too-large" || len(files.files) != 0 {
		t.Fatal(use, len(files.files))
	}
}

func TestBusyAgentIsNoCache(t *testing.T) {
	h := Head{Agent: testAgent, Key: testKey, Size: 1, Limit: -1, Most: -1}
	dir := testCacheDir(t)
	wait := agentWait
	agentWait = 50 * time.Millisecond
	defer func() { agentWait = wait }()
	first, err := openStore(dir, h, nobody)
	if errors.Is(err, errNotBuilt) {
		t.Skip("needs the disk (disk.go)")
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openStore(dir, h, nobody); !errors.Is(err, errBusy) {
		t.Fatal(err)
	}
	finish(t, first)
	second, err := openStore(dir, h, nobody)
	if err != nil {
		t.Fatal(err)
	}
	finish(t, second)
}

func TestBusyIsPassedOn(t *testing.T) {
	fakeDisk(t, nil, Use{}, errBusy)
	if _, err := openStore("", Head{Agent: testAgent, Key: testKey}, nobody); !errors.Is(err, errBusy) {
		t.Fatal(err)
	}
}

func openFiles(t *testing.T) int {
	t.Helper()
	names, err := os.ReadDir("/proc/self/fd")
	must(t, err)
	return len(names)
}

// "keep" opens the store anew after each end: nothing may stay open.
func TestStoreLeavesNothingOpen(t *testing.T) {
	dir := testCacheDir(t)
	swap(t, &agentWait, 0)
	h := diskHead(testAgent)
	h.Key = testKey
	before := openFiles(t)
	s, err := openStore(dir, h, nobody)
	must(t, err)
	during := openFiles(t)
	if _, err := openStore(dir, h, nobody); !errors.Is(err, errBusy) {
		t.Fatal(err)
	}
	if n := openFiles(t); n != during {
		t.Errorf("a busy agent leaves %d open", n-during)
	}
	finish(t, s)
	if n := openFiles(t); n != before {
		t.Errorf("the end of the store leaves %d open", n-before)
	}
}

// A disk that is full from some moment on, for whatever is written.
type fillingFiles struct {
	*memFiles
	isFull error // nil: there is room
	tries  int
}

func (f *fillingFiles) put(name string, data []byte, alive func()) error {
	if f.isFull != nil {
		f.tries++
		return f.isFull
	}
	return f.memFiles.put(name, data, alive)
}

// The disk fills up before the last index: what an index on the disk names
// stays, and only what no index names goes.
func TestFullDiskKeepsWhatAnIndexNames(t *testing.T) {
	swap(t, &indexEvery, 4)
	files := &fillingFiles{memFiles: newMemFiles()}
	s := testStore(t, files, 1<<30)
	b := noise(1, packSize)
	var sums []Sum
	for i := range 14 {
		b[0] = byte(i)
		sums = append(sums, write(t, s, b))
	}
	if err := s.wait(); err != nil {
		t.Fatal(err)
	}
	files.isFull = errDiskFull
	if use := finish(t, s); use.Kept || use.Why != "disk-full" {
		t.Fatal(use)
	}
	// 14 packs, the last index after 12 of them; a file is named once it is whole
	s = testStore(t, files, 1<<30)
	there, _ := s.Have(sums)
	n := 0
	for i, is := range there {
		if is {
			n++
			b[0] = byte(i)
			wantRead(t, s, sums[i], b)
		}
	}
	if n < 11 || n > 12 {
		t.Error("there are", n, "files")
	}
	if names, _ := files.names(); len(names) != n+1 {
		t.Error("files:", len(names))
	}
	if files.tries > 5 {
		t.Error("tries:", files.tries)
	}
}

// With no index yet, only as much goes as the index needs.
func TestFullDiskTakesLittleForTheFirstIndex(t *testing.T) {
	files := newCountedFiles()
	files.full = errDiskFull
	s := testStore(t, files, 1<<30)
	b := noise(1, packSize)
	for i := range 10 {
		b[0] = byte(i)
		write(t, s, b)
	}
	if err := s.wait(); err != nil {
		t.Fatal(err)
	}
	_, size := files.packs()
	files.limit = int64(size) + 10
	finish(t, s)
	if packs, _ := files.packs(); len(packs) != 9 {
		t.Error("packs:", len(packs))
	}
	if names, _ := files.names(); !slices.Contains(names, indexName) {
		t.Error("no index")
	}
}
