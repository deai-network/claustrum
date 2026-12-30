package main

// The kit for the tests of the whole program on a real disk: the engine's side
// of a "lay" that answers what is asked for, "keep" with its clients, a folder's
// list, and the comparison of an archive with a folder.

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// folderList is the list of what lies at root, the folder itself too.
func folderList(t *testing.T, root string) List {
	t.Helper()
	var l List
	first := map[uint64]string{}
	must(t, filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return err
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		e := Entry{Path: name, Mode: st.Mode & 0o7777, Mtime: st.Mtim.Sec, UID: int64(st.Uid), GID: int64(st.Gid),
			User: "agent", Group: "agents"}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			e.Kind = 'd'
		case unix.S_IFLNK:
			if e.Target = first[st.Ino]; e.Target != "" {
				e.Kind = 'h'
				break
			}
			first[st.Ino] = name
			e.Kind = 'l'
			if e.Target, err = os.Readlink(path); err != nil {
				return err
			}
		case unix.S_IFREG:
			if e.Target = first[st.Ino]; e.Target != "" {
				e.Kind = 'h'
				break
			}
			first[st.Ino] = name
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			e.Kind, e.Size, e.Sum = 'f', int64(len(b)), sha256.Sum256(b)
		default:
			e.Kind = 'o'
		}
		l = append(l, e)
		return nil
	}))
	return l
}

func contentsSize(l List) (n int64) {
	for _, e := range l {
		if e.Kind == 'f' {
			n += e.Size
		}
	}
	return n
}

// giveFrom is what the engine answers with, read from the folder.
func giveFrom(root string, entries List) ([]byte, error) {
	var out bytes.Buffer
	z, _ := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	w := tar.NewWriter(z)
	for _, e := range entries {
		h := &tar.Header{Typeflag: tar.TypeFifo, Name: e.Path, Mode: 0o600, Format: tar.FormatGNU}
		var b []byte
		if e.Kind == 'f' {
			var err error
			if b, err = os.ReadFile(filepath.Join(root, e.Path)); err != nil {
				return nil, err
			}
			h.Typeflag, h.Size = tar.TypeReg, e.Size
		}
		if err := w.WriteHeader(h); err != nil {
			return nil, err
		}
		if _, err := w.Write(b); err != nil {
			return nil, err
		}
	}
	err := errors.Join(w.Close(), z.Close())
	return out.Bytes(), err
}

// wanted is the positions that a "want" names.
func wanted(want string) (at []int, err error) {
	for r := range strings.SplitSeq(want, ",") {
		var from, to int
		if n, _ := fmt.Sscanf(r, "%d-%d", &from, &to); n == 1 {
			to = from
		} else if n == 0 {
			return nil, fmt.Errorf("want %q", want)
		}
		for i := from; i <= to; i++ {
			at = append(at, i)
		}
	}
	return at, nil
}

// program runs the command with these three and gives its exit code, -1 when it
// was killed.
type program func(args []string, stdin, stdout, back *os.File) int

// here runs it in this process.
func here(args []string, stdin, stdout, back *os.File) int {
	return runProgram(args, stdin, stdout, back, io.Discard)
}

type laid struct {
	code    int
	archive []byte
	asked   []int // positions, all times together
	end     *layEnd
	failed  *failure
}

// layFrom runs "lay" and is the engine to it: what is asked for comes from the
// folder at root.
func layFrom(t *testing.T, run program, args []string, head map[string]any, l List, root string) laid {
	t.Helper()
	inR, inW, err := os.Pipe()
	must(t, err)
	outR, outW, err := os.Pipe()
	must(t, err)
	backR, backW, err := os.Pipe()
	must(t, err)
	var got laid
	output := make(chan []byte)
	go func() {
		b, _ := io.ReadAll(outR)
		output <- b
	}()
	talked := make(chan error)
	go func() {
		// a write fails when the program is gone, and then its lines end
		inW.Write(newInput().head(head).list((&listBuilder{list: l}).gz()).Bytes())
		var failed error
		for lines := bufio.NewScanner(backR); lines.Scan(); {
			var said line
			if err := json.Unmarshal(lines.Bytes(), &said); err != nil {
				failed = errors.Join(failed, err)
				continue
			}
			if said.Want != nil && *said.Want != "" {
				at, err := wanted(*said.Want)
				targz := []byte(nil)
				if err == nil {
					targz, err = giveFrom(root, pick(l, at...))
				}
				failed = errors.Join(failed, err)
				got.asked = append(got.asked, at...)
				inW.Write(newInput().given(targz).Bytes())
			}
			got.end, got.failed = said.End, said.Failed
		}
		talked <- failed
	}()
	got.code = run(append([]string{"lay"}, args...), inR, outW, backW)
	for _, f := range []*os.File{inR, outW, backW} {
		f.Close()
	}
	got.archive = <-output
	must(t, <-talked)
	for _, f := range []*os.File{inW, outR, backR} {
		f.Close()
	}
	return got
}

// fillFrom runs "fill" of the folder at root as one part.
func fillFrom(t *testing.T, run program, args []string, head map[string]any, l List, root string) filled {
	t.Helper()
	head = maps.Clone(head)
	head["parts"] = []map[string]any{{"at": ""}}
	inR, inW, err := os.Pipe()
	must(t, err)
	outR, outW, err := os.Pipe()
	must(t, err)
	go func() {
		inW.Write(newInput().head(head).list((&listBuilder{list: l}).gz()).Bytes())
		inW.Close()
	}()
	output := make(chan []byte)
	go func() {
		b, _ := io.ReadAll(outR)
		output <- b
	}()
	code := run(append([]string{"fill", "--folder", root}, args...), inR, outW, nil)
	inR.Close()
	outW.Close()
	got := filled{code: code, output: string(<-output)}
	outR.Close()
	var line struct {
		End fillEnd `json:"end"`
	}
	if code == exitDone {
		must(t, json.Unmarshal([]byte(got.output), &line))
	}
	got.end = line.End
	return got
}

// headFor is the head for a session with this list.
func headFor(l List) map[string]any {
	h := testHead()
	h["size"] = contentsSize(l) + 1
	return h
}

// doorHead is the head of a "lay" or a "fill" at the door.
func doorHead() map[string]any { return map[string]any{"v": 1, "token": testToken} }

// keepRun is a "keep" on the real disk.
type keepRun struct {
	t        *testing.T
	socket   string
	in, out  *os.File
	lines    *bufio.Reader
	code     chan int
	isReady  bool
	finished *Use // its last line
	ended    int
}

// startKeepOn runs "keep" on the cache at dir and waits until it is ready or
// gone.
func startKeepOn(t *testing.T, run program, dir string, head map[string]any) *keepRun {
	t.Helper()
	inR, inW, err := os.Pipe()
	must(t, err)
	outR, outW, err := os.Pipe()
	must(t, err)
	k := &keepRun{t: t, socket: filepath.Join(shortDir(t), "d"), in: inW, out: outR,
		lines: bufio.NewReader(outR), code: make(chan int, 1)}
	head = maps.Clone(head)
	head["token"] = testToken
	go func() {
		code := run([]string{"keep", "--cache", dir, "--door", k.socket}, inR, outW, nil)
		inR.Close()
		outW.Close()
		k.code <- code
	}()
	inW.Write(newInput().head(head).Bytes())
	line, _ := k.lines.ReadString('\n')
	k.isReady = line == `{"ready":true}`+"\n"
	return k
}

// keepOn is a "keep" in this process that has to be ready.
func keepOn(t *testing.T, dir string, change map[string]any) *keepRun {
	t.Helper()
	head := testHead()
	head["size"] = 100 << 20
	maps.Copy(head, change)
	k := startKeepOn(t, here, dir, head)
	if !k.isReady {
		t.Fatal("keep is not ready:", <-k.code)
	}
	return k
}

func (k *keepRun) args() []string { return []string{"--door", k.socket} }

func (k *keepRun) fill(root string, l *listBuilder) filled {
	k.t.Helper()
	return fillFrom(k.t, here, k.args(), doorHead(), l.list, root)
}

// stop closes keep's input and waits for its end.
func (k *keepRun) stop() int {
	k.in.Close()
	rest, _ := io.ReadAll(k.lines)
	k.ended = <-k.code
	k.out.Close()
	var line struct{ End *Use }
	json.Unmarshal(rest, &line)
	k.finished = line.End
	return k.ended
}

// end is stop for a keep that nothing happened to.
func (k *keepRun) end() Use {
	k.t.Helper()
	if code := k.stop(); code != exitDone || k.finished == nil {
		k.t.Fatal("keep ended with", code)
	}
	return *k.finished
}

// wantArchive fails when the archive isn't that of the list.
func wantArchive(t *testing.T, what string, targz []byte, l List) {
	t.Helper()
	got := map[string]Entry{}
	for _, m := range membersOf(t, targz) {
		path := strings.TrimPrefix(m.Path, "./")
		if m.Kind == 'd' {
			path = cmp.Or(strings.TrimSuffix(path, "/"), ".")
		}
		e := Entry{Kind: m.Kind, Mode: uint32(m.Mode), Mtime: m.Mtime, UID: int64(m.UID), GID: int64(m.GID),
			User: m.User, Group: m.Group, Path: path, Target: m.Target}
		switch m.Kind {
		case 'f':
			e.Size, e.Sum = m.Size, sumOf(m.Contents)
		case 'h':
			e.Target = strings.TrimPrefix(m.Target, "./")
		}
		if old, twice := got[path]; twice && (e.Kind != 'd' || old.Mode&0o700 != 0o700) {
			t.Fatalf("%s: %q is there twice", what, path)
		}
		got[path] = e // of a folder the second one counts
	}
	want := map[string]Entry{}
	for _, e := range l {
		want[e.Path] = e
	}
	sameLinks(got)
	sameLinks(want)
	for path, e := range want {
		if got[path] != e {
			t.Fatalf("%s: %q is\n%+v, not\n%+v", what, path, got[path], e)
		}
	}
	if len(got) != len(l) {
		t.Fatalf("%s: %d entries, not %d", what, len(got), len(l))
	}
}

// sameLinks makes all names of a link alike: which of them is the link and which
// a further name is the archive's own affair.
func sameLinks(all map[string]Entry) {
	names := map[string][]string{}
	for path, e := range all {
		if e.Kind == 'h' && all[e.Target].Kind == 'l' {
			names[e.Target] = append(names[e.Target], path)
		}
	}
	for link, further := range names {
		further = append(further, link)
		slices.Sort(further)
		text := all[link].Target
		for _, path := range further {
			e := all[path]
			e.Kind, e.Target = 'l', text+"\x00"+strings.Join(further, "\x00")
			all[path] = e
		}
	}
}

// wantNothingUnnamed fails when the cache has anything but whole agents, or the
// test's agent has a file that its index doesn't name or misses one that it
// names.
func wantNothingUnnamed(t *testing.T, what, dir string) {
	t.Helper()
	for _, name := range entriesOf(t, dir) {
		if name != lockName && !isHex32(name) {
			t.Fatalf("%s: %q lies in the cache", what, name)
		}
	}
	files := newMemFiles()
	there := []string{}
	for _, name := range entriesOf(t, filepath.Join(dir, testAgent)) {
		if name == lockName || name == usedName {
			continue
		}
		there = append(there, name)
		b, err := os.ReadFile(filepath.Join(dir, testAgent, name))
		must(t, err)
		files.files[name] = b
	}
	if len(there) == 0 {
		return // nothing was ever stored
	}
	s := &packStore{agent: files, cache: filepath.Base(dir), owner: testAgent, key: testKey, alive: nobody}
	s.forgetAll()
	index, err := open(testKey, s.sealedAs("index", indexName), files.files[indexName])
	if err != nil || !s.decodeIndex(index) {
		t.Fatalf("%s: the index doesn't open: %v; there is %v", what, err, there)
	}
	named := append(slices.Collect(maps.Keys(s.packs)), indexName)
	slices.Sort(named)
	slices.Sort(there)
	if !slices.Equal(named, there) {
		t.Fatalf("%s: there is %v, named is %v", what, there, named)
	}
}

func entriesOf(t *testing.T, dir string) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	must(t, err)
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// cloneCache makes a cache folder at to with what the one at from has. Stored
// files are never written over, so both share them; to change one, replace it.
func cloneCache(t *testing.T, from, to string) {
	t.Helper()
	must(t, filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, _ := filepath.Rel(from, path)
		target := filepath.Join(to, name)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o700)
		case d.Name() == lockName || d.Name() == usedName:
			return os.WriteFile(target, nil, 0o600)
		}
		return os.Link(path, target)
	}))
}

// othersOf are the positions that a full cache still has to ask for.
func othersOf(l List) (at []int) {
	for i, e := range l {
		if e.Kind == 'o' {
			at = append(at, i)
		}
	}
	return at
}

func filesOf(l List) (at []int) {
	for i, e := range l {
		if e.Kind == 'f' || e.Kind == 'o' {
			at = append(at, i)
		}
	}
	return at
}
