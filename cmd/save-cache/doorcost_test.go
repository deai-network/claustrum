package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// calls counts what one half of the door asks of the system.
type calls struct {
	net.Conn
	reads, writes atomic.Int64
}

func (c *calls) Read(b []byte) (int, error)  { c.reads.Add(1); return c.Conn.Read(b) }
func (c *calls) Write(b []byte) (int, error) { c.writes.Add(1); return c.Conn.Write(b) }

// countedDoor is a door to the store s, with the calls of both halves counted.
func countedDoor(t *testing.T, s Store) (client Store, folder, keep *calls) {
	t.Helper()
	l, err := net.Listen("unix", filepath.Join(shortDir(t), "d"))
	must(t, err)
	defer l.Close()
	near, err := net.Dial("unix", l.Addr().String())
	must(t, err)
	far, err := l.Accept()
	must(t, err)
	folder, keep = &calls{Conn: near}, &calls{Conn: far}
	d := &door{token: []byte(testToken), done: make(chan struct{}), place: make(chan struct{}, 1),
		clients: map[net.Conn]bool{}, store: s}
	d.wg.Add(1)
	go d.client(keep)
	if client, err = newDoorStore(folder, testToken); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { near.Close(); d.wg.Wait() })
	return client, folder, keep
}

// Small files go through the door in groups: a round trip for each would cost
// more than all the rest. And none has a buffer of its own.
func TestSmallFileCostsLittleAtTheDoor(t *testing.T) {
	const files, size = 200, 1000
	s, folder, keep := countedDoor(t, testStore(t, newMemFiles(), files*size))
	var sums []Sum
	var contents [][]byte
	for i := range files {
		contents = append(contents, noise(uint64(i), size))
		sums = append(sums, sumOf(string(contents[i])))
	}
	few := func(what string, do func(i int) error) {
		t.Helper()
		counts := map[string]*atomic.Int64{
			"the folder's half writes": &folder.writes, "the folder's half reads": &folder.reads,
			"the keeping half writes": &keep.writes, "the keeping half reads": &keep.reads,
		}
		before := map[string]int64{}
		for who, n := range counts {
			before[who] = n.Load()
		}
		var was, is runtime.MemStats
		runtime.ReadMemStats(&was)
		for i := range files {
			must(t, do(i))
		}
		runtime.ReadMemStats(&is)
		for who, n := range counts {
			if n := n.Load() - before[who]; n > files/8 {
				t.Errorf("%s: %s %d times for %d files", what, who, n, files)
			}
		}
		if each := (is.TotalAlloc - was.TotalAlloc) / files; each > 64<<10 { // the first packing and opening are in it too
			t.Errorf("%s: %d bytes of memory for a file of %d", what, each, size)
		}
	}
	few("write", func(i int) error { return s.Write(sums[i], size, nobody, bytes.NewReader(contents[i])) })
	willRead(s, sums, size)
	few("read", func(i int) error { return s.Read(sums[i], nobody, io.Discard) })
}

// dribble gives one byte at a time, and at its end an error of its own.
type dribble struct {
	b   []byte
	err error
}

func (d *dribble) Read(b []byte) (int, error) {
	if len(d.b) == 0 {
		return 0, d.err
	}
	n := copy(b[:1], d.b)
	d.b = d.b[n:]
	return n, nil
}

func TestContentsThatComeByteByByteAtTheDoor(t *testing.T) {
	s, folder, _ := countedDoor(t, testStore(t, newMemFiles(), 1<<20))
	for _, size := range []int{1, 1000, sentWhole - 1, sentWhole, sentWhole + 1, 300 << 10} {
		contents := noise(uint64(size), size)
		sum := sumOf(string(contents))
		if err := s.Write(sum, int64(size), nobody, &dribble{contents[:size-1], io.ErrUnexpectedEOF}); err != io.ErrUnexpectedEOF {
			t.Errorf("%d bytes, cut off: %v", size, err)
		}
		if have(t, s, sum) {
			t.Errorf("%d bytes, cut off, are kept", size)
		}
		before := folder.writes.Load()
		must(t, s.Write(sum, int64(size), nobody, &dribble{contents, io.EOF}))
		if n := folder.writes.Load() - before; size <= sentWhole && n > 1 {
			t.Errorf("%d bytes went out in %d calls", size, n)
		}
		wantRead(t, s, sum, contents)
	}
}

// willRead tells the store which files are read next, as "lay" does.
func willRead(s Store, sums []Sum, size int) {
	var l List
	var at []int
	for i, sum := range sums {
		l = append(l, Entry{Kind: 'f', Path: "x", Size: int64(size), Sum: sum})
		at = append(at, i)
	}
	foretell(s, l, at)
}

// several are n files of size bytes.
func several(n, size int) (sums []Sum, contents [][]byte) {
	for i := range n {
		contents = append(contents, noise(uint64(1000+i), size))
		sums = append(sums, sumOf(string(contents[i])))
	}
	return sums, contents
}

// What is wrong is told at once and for that file alone; the others of its group
// are kept, whatever is asked next.
func TestWrongFileAmongOthersAtTheDoor(t *testing.T) {
	m := newMemStore()
	s, _, _ := countedDoor(t, m)
	sums, contents := several(40, 1000)
	for i, sum := range sums {
		if err := s.Write(sum, 1000, nobody, bytes.NewReader(contents[i])); err != nil {
			t.Fatal(i, err)
		}
		for what, wrong := range map[string][]byte{
			"other contents": contents[(i+1)%40], "short": contents[i][:999], "long": append([]byte{}, append(contents[i], 1)...),
		} {
			if err := s.Write(sum, 1000, nobody, bytes.NewReader(wrong)); err != ErrWrong {
				t.Fatalf("%s: %v", what, err)
			}
		}
	}
	there, err := s.Have(sums)
	must(t, err)
	if slices.Contains(there, false) || len(m.files) != 40 {
		t.Error(there, len(m.files))
	}
}

// A store that gets full says so within a group or two; what had room is kept.
func TestStoreThatGetsFullBehindTheDoor(t *testing.T) {
	m := newMemStore()
	m.limit = 100 * 1000
	s, _, _ := countedDoor(t, m)
	sums, contents := several(300, 1000)
	full := 0
	for i, sum := range sums {
		if err := s.Write(sum, 1000, nobody, bytes.NewReader(contents[i])); errors.Is(err, ErrFull) {
			full = i
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if full < 100 || full > 100+2*groupMost {
		t.Error("full was said at file", full)
	}
	there, err := s.Have(sums)
	must(t, err)
	if n := slices.Index(there, false); n != 100 || m.used() != 100*1000 {
		t.Error("kept:", n, m.used())
	}
}

// What is read is what was asked for, also where not all that was foretold is
// read, something is gone, or other requests come between.
func TestReadsOtherThanForetold(t *testing.T) {
	m := newMemStore()
	s, _, _ := countedDoor(t, m)
	sums, contents := several(60, 1000)
	for i := range contents {
		m.put(string(contents[i]))
	}
	long := noise(5, 100_000)
	m.put(string(long))
	sums, contents = slices.Insert(sums, 30, sumOf(string(long))), slices.Insert(contents, 30, long)
	var l List
	var at []int
	for i, sum := range sums {
		l, at = append(l, Entry{Kind: 'f', Size: int64(len(contents[i])), Sum: sum}), append(at, i)
	}
	foretell(s, l, at)
	m.damage(sums[5])
	m.damage(sums[29])
	for i, sum := range sums {
		switch {
		case i == 5 || i == 29:
			if err := s.Read(sum, nobody, io.Discard); err != ErrGone {
				t.Fatal(i, err)
			}
			continue
		case i%7 == 3: // not read at all
			continue
		case i%11 == 4: // one that isn't its turn
			wantRead(t, s, sums[0], contents[0])
		case i%11 == 6:
			if !have(t, s, sum) {
				t.Fatal(i)
			}
		case i%11 == 8:
			must(t, s.Write(sumOf("new"), 3, nobody, strings.NewReader("new")))
		}
		wantRead(t, s, sum, contents[i])
	}
	foretell(s, l, at[40:])
	wantRead(t, s, sums[40], contents[40])
	if _, err := s.Finish(nobody); err != nil { // with some on their way
		t.Fatal(err)
	}
}

// A client that is slow, as "lay" is with a slow tar, isn't hung up on for what
// it asked for ahead: a group's answers have their room on the way.
func TestSlowReaderOfAGroupIsNotHungUpOn(t *testing.T) {
	set(t, &doorTaken, 50*time.Millisecond)
	set(t, &doorEvery, 0)
	m := newMemStore() // it gives a sign of life at each
	s, _, _ := countedDoor(t, m)
	sums, contents := several(groupMost, 3000)
	for i := range contents {
		m.put(string(contents[i]))
	}
	m.damage(sums[groupMost-1])
	willRead(s, sums, 3000)
	for i, sum := range sums[:groupMost-1] {
		var out bytes.Buffer
		must(t, s.Read(sum, nobody, &out))
		if !bytes.Equal(out.Bytes(), contents[i]) {
			t.Fatal(i)
		}
		if i%8 == 0 {
			time.Sleep(150 * time.Millisecond)
		}
	}
	if err := s.Read(sums[groupMost-1], nobody, io.Discard); err != ErrGone {
		t.Fatal(err)
	}
}
