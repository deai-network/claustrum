package main

import (
	"bytes"
	"io"
	"net"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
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

// A small file costs each half one call to send and one to receive, and no
// buffer of its own.
func TestSmallFileCostsLittleAtTheDoor(t *testing.T) {
	const files, size = 200, 1000
	s, folder, keep := countedDoor(t, testStore(t, newMemFiles(), files*size))
	var sums []Sum
	var contents [][]byte
	for i := range files {
		contents = append(contents, noise(uint64(i), size))
		sums = append(sums, sumOf(string(contents[i])))
	}
	// a few calls are for the token and for what comes in two parts by chance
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
			if n := n.Load() - before[who]; n > files*11/10 {
				t.Errorf("%s: %s %d times for %d files", what, who, n, files)
			}
		}
		if each := (is.TotalAlloc - was.TotalAlloc) / files; each > 64<<10 { // the first packing and opening are in it too
			t.Errorf("%s: %d bytes of memory for a file of %d", what, each, size)
		}
	}
	few("write", func(i int) error { return s.Write(sums[i], size, nobody, bytes.NewReader(contents[i])) })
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
		if n := folder.writes.Load() - before; size <= sentWhole && n != 1 {
			t.Errorf("%d bytes went out in %d calls", size, n)
		}
		wantRead(t, s, sum, contents)
	}
}
