package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestListKeepsBytesOfNames(t *testing.T) {
	gz, err := os.ReadFile("testdata/list.gz")
	if err != nil {
		t.Fatal(err)
	}
	fields, err := os.ReadFile("testdata/list.fields")
	if err != nil {
		t.Fatal(err)
	}
	got, err := readList(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	like := func(e Entry) Entry {
		e.Mtime, e.UID, e.GID = 1_700_000_000, 1000, 1000
		if e.User == "-" {
			e.User, e.Group = "", ""
		} else {
			e.User, e.Group = "agent", "agents"
		}
		return e
	}
	want := List{
		like(Entry{Kind: 'd', Mode: 0o755, Path: "dir"}),
		like(Entry{Kind: 'f', Mode: 0o644, Size: 3, Path: "dir/a\nline break", Sum: sha256.Sum256([]byte("abc"))}),
		like(Entry{Kind: 'f', Mode: 0o644, Path: "dir/not \xff\xfe utf-8", Sum: sha256.Sum256(nil)}),
		like(Entry{Kind: 'f', Mode: 0o4755, Size: 9 << 30, Path: "big", Sum: sha256.Sum256([]byte("big"))}),
		like(Entry{Kind: 'l', Mode: 0o777, Path: "link", Target: "dir/a\nline break"}),
		like(Entry{Kind: 'h', Mode: 0o644, Path: "hard", Target: "big", User: "-"}),
		like(Entry{Kind: 'o', Mode: 0o600, Path: "pipe"}),
	}
	want[2].Mtime = -86400
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	// the kit's builder writes the same bytes
	if b := (&listBuilder{list: got}).fields(); !bytes.Equal(b, fields) {
		t.Errorf("the kit writes\n%q\nwant\n%q", b, fields)
	}
	// and through standard input, in several frames
	in := newInput()
	in.frame(frameList, gz[:10]).frame(frameList, nil).frame(frameList, gz[10:]).frame(frameListEnd, nil)
	in.list(listOf().file("x", "y").gz())
	e := newEngine(&in.Buffer)
	if l, err := e.list(nobody); err != nil || !reflect.DeepEqual(l, want) {
		t.Fatal(l, err)
	}
	if l, err := e.list(nobody); err != nil || len(l) != 1 || l[0].Path != "x" {
		t.Fatal("the second list:", l, err)
	}
}

func TestListWithoutItsEndIsBadInput(t *testing.T) {
	whole := listOf().dir("d").file("d/a", "text").fields()
	if _, err := readList(bytes.NewReader(gzipOf(whole))); err != nil {
		t.Fatal(err)
	}
	bad := map[string][]byte{
		"nothing":       {},
		"no version":    []byte("2\x00end\x000\x00"),
		"no end":        whole[:bytes.LastIndex(whole, []byte("end\x00"))],
		"no number":     whole[:len(whole)-2],
		"wrong number":  append(bytes.Clone(whole[:len(whole)-2]), "3\x00"...),
		"more follows":  append(bytes.Clone(whole), "x\x00"...),
		"half an entry": whole[:20],
		"unknown kind":  bytes.Replace(whole, []byte("d\x00493"), []byte("z\x00493"), 1),
		"no number set": bytes.Replace(whole, []byte("d\x00493"), []byte("d\x00x"), 1),
		"file, no sum":  []byte("1\x00f\x00420\x000\x000\x000\x000\x00\x00\x00a\x00\x00\x00end\x001\x00"),
	}
	for name, data := range bad {
		if _, err := readList(bytes.NewReader(gzipOf(data))); codeOf(err) != "bad-input" {
			t.Errorf("%s: %v", name, err)
		}
	}
	gz := gzipOf(whole)
	for name, data := range map[string][]byte{"not packed": whole, "cut": gz[:len(gz)-4]} {
		if _, err := readList(bytes.NewReader(data)); codeOf(err) != "bad-input" {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, in := range map[string]*input{
		"no l":        newInput().frame(frameList, gz),
		"a G between": newInput().frame(frameList, gz[:5]).frame(frameGiven, nil),
		"l with data": newInput().frame(frameList, gz).frame(frameListEnd, []byte("x")),
	} {
		if _, err := newEngine(&in.Buffer).list(nobody); codeOf(err) != "bad-input" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestListFieldOrEntriesTooManyIsBadInput(t *testing.T) {
	name := strings.Repeat("n", 64<<10)
	if l, err := readList(bytes.NewReader(listOf().file(name, "x").gz())); err != nil || l[0].Path != name {
		t.Fatal("a field of 64 KiB:", err)
	}
	if _, err := readList(bytes.NewReader(listOf().file(name+"n", "x").gz())); codeOf(err) != "bad-input" {
		t.Error("a field over 64 KiB:", err)
	}
	// a field without end is refused after 64 KiB, not read to its end
	endless := &countingReader{r: bytes.NewReader(gzipNothing(append([]byte("1\x00"), bytes.Repeat([]byte("n"), 4<<20)...)))}
	if _, err := readList(endless); codeOf(err) != "bad-input" || endless.n > 1<<20 {
		t.Error("an endless field:", err, endless.n)
	}

	if maxEntries != 2_000_000 {
		t.Fatal("the limit is", maxEntries)
	}
	old := maxEntries
	t.Cleanup(func() { maxEntries = old })
	maxEntries = 3
	if l, err := readList(bytes.NewReader(listOf().dir("a").dir("b").dir("c").gz())); err != nil || len(l) != 3 {
		t.Fatal(err)
	}
	if _, err := readList(bytes.NewReader(listOf().dir("a").dir("b").dir("c").dir("d").gz())); codeOf(err) != "bad-input" {
		t.Error("one entry too many:", err)
	}
}

// gzipNothing is data in gzip's form without packing, so that the bytes read
// tell how far the reader got.
func gzipNothing(data []byte) []byte {
	var out bytes.Buffer
	w, _ := gzip.NewWriterLevel(&out, gzip.NoCompression)
	w.Write(data)
	w.Close()
	return out.Bytes()
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n += n
	return n, err
}
