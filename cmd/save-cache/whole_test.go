package main

// The whole program on a real disk: folders that change at random, kills at
// every step, and what somebody who looks at the disk can read.

import (
	"bytes"
	"cmp"
	"compress/flate"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

// A folder that changes at random.

type changing struct {
	t    *testing.T
	rng  *rand.Rand
	root string
	long bool // has files of several packs
}

// oddNames are what a folder may have and a program may stumble over.
var oddNames = []string{"a", "b.txt", "with space", "line\nbreak", "not-utf8-\xff\xfe", "-rf", "*", `back\slash`, "\"quoted\"",
	"árvíztűrő", "tab\there", strings.Repeat("long", 40), "...", "~", "$HOME", "x{y,z}", ".hidden", "end", "1", " "}

func newChanging(t *testing.T, seed uint64) *changing {
	c := &changing{t: t, rng: rand.New(rand.NewPCG(seed, 6)), root: t.TempDir(), long: seed%5 == 0}
	t.Cleanup(func() { c.writable(c.root) }) // so that it can be removed
	return c
}

// below is every name in the folder, its own first.
func (c *changing) below(kinds fs.FileMode, take bool) (all []string) {
	filepath.WalkDir(c.root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && (d.Type()&fs.ModeType == kinds) == take {
			all = append(all, path)
		}
		return nil
	})
	return all
}

func (c *changing) one(of []string) string {
	if len(of) == 0 {
		return filepath.Join(c.root, "nothing")
	}
	return of[c.rng.IntN(len(of))]
}

func (c *changing) folder() string { return c.one(c.below(fs.ModeDir, true)) }
func (c *changing) file() string   { return c.one(c.below(0, true)) }
func (c *changing) fresh() string  { return filepath.Join(c.folder(), c.one(oddNames)) }

func (c *changing) contents() []byte {
	n := []int{0, 1, c.rng.IntN(200), c.rng.IntN(5000), c.rng.IntN(100_000)}[c.rng.IntN(5)]
	if c.long && c.rng.IntN(4) == 0 {
		n = []int{packSize - 1, packSize, packSize + 1, packSize + c.rng.IntN(packSize)}[c.rng.IntN(4)]
	}
	if c.rng.IntN(2) == 0 {
		return bytes.Repeat([]byte("the same line again\n"), n/20+1)[:n]
	}
	return noise(uint64(c.rng.IntN(1<<24)), n)
}

// write leaves what is no plain file alone: a pipe would never open, and a link
// leads out of the folder.
func (c *changing) write(name string, b []byte) {
	if st, err := os.Lstat(name); err != nil || st.Mode().IsRegular() {
		os.WriteFile(name, b, 0o600)
	}
}

func (c *changing) writable(root string) {
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if d != nil && (d.IsDir() || d.Type().IsRegular()) {
			os.Chmod(path, 0o700)
		}
		return nil
	})
}

// change does up to 15 things. One that can't be done there is left out.
func (c *changing) change() {
	c.writable(c.root)
	for range 1 + c.rng.IntN(15) {
		switch c.rng.IntN(14) {
		case 0, 1, 2:
			c.write(c.fresh(), c.contents())
		case 3: // grown, as a conversation
			if f, err := os.OpenFile(c.file(), os.O_WRONLY|os.O_APPEND, 0); err == nil {
				f.Write(c.contents())
				f.Close()
			}
		case 4: // changed in its middle
			name := c.file()
			if b, err := os.ReadFile(name); err == nil && len(b) > 0 {
				b[c.rng.IntN(len(b))] ^= 1
				c.write(name, b)
			}
		case 5: // shorter
			name := c.file()
			if st, err := os.Stat(name); err == nil && st.Mode().IsRegular() {
				os.Truncate(name, c.rng.Int64N(st.Size()+1))
			}
		case 6:
			if name := c.one(c.below(1<<30, false)); name != c.root {
				os.RemoveAll(name)
			}
		case 7, 8:
			os.Mkdir(c.fresh(), 0o700)
		case 9:
			os.Symlink([]string{"a", "../..", "/etc/passwd", "no\nwhere\xff", "."}[c.rng.IntN(5)], c.fresh())
		case 10:
			os.Link(c.file(), c.fresh())
		case 13:
			os.Link(c.one(c.below(fs.ModeSymlink, true)), c.fresh())
		case 11:
			unix.Mkfifo(c.fresh(), 0o600)
		case 12: // the same contents at another place, or moved
			from, to := c.file(), c.fresh()
			if b, err := os.ReadFile(from); err == nil && c.rng.IntN(2) == 0 {
				c.write(to, b)
			} else {
				os.Rename(from, to)
			}
		}
	}
	// modes and times, the deepest first: a folder's time changes with what is in it
	all := c.below(1<<30, false)
	slices.Reverse(all)
	for _, path := range all {
		var st unix.Stat_t
		must(c.t, unix.Lstat(path, &st))
		at := unix.Timespec{Sec: c.rng.Int64N(3_000_000_000) - 1_000_000_000} // from 1938
		must(c.t, unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{at, at}, unix.AT_SYMLINK_NOFOLLOW))
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			must(c.t, unix.Chmod(path, []uint32{0o700, 0o755, 0o500, 0o555, 0o1777}[c.rng.IntN(5)]))
		case unix.S_IFREG:
			must(c.t, unix.Chmod(path, []uint32{0o600, 0o644, 0o400, 0o755}[c.rng.IntN(4)]))
		}
	}
}

// wantUnpacked fails when tar doesn't make the same folder of the archive.
func wantUnpacked(t *testing.T, what string, targz []byte, l List) {
	t.Helper()
	to, err := os.MkdirTemp(t.TempDir(), "")
	must(t, err)
	defer func() {
		(&changing{}).writable(to)
		os.RemoveAll(to)
	}()
	cmd := exec.Command("tar", "-xpzf", "-", "-C", to)
	cmd.Stdin = bytes.NewReader(targz)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: tar: %v %s", what, err, out)
	}
	if got := folderList(t, to); !reflect.DeepEqual(got, l) {
		for i := range min(len(got), len(l)) {
			if got[i] != l[i] {
				t.Fatalf("%s: unpacked is\n%+v, not\n%+v", what, got[i], l[i])
			}
		}
		t.Fatalf("%s: %d entries unpacked, not %d", what, len(got), len(l))
	}
}

// damageOne writes 100 other bytes into one stored file, or into all there are
// of a shorter one.
func damageOne(t *testing.T, rng *rand.Rand, dir string) {
	t.Helper()
	name := storedFile(t, rng, dir, true)
	b, err := os.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return // a folder without files: nothing is stored
	}
	must(t, err)
	for i := range 100 {
		b[(rng.IntN(len(b))+i)%len(b)] ^= byte(1 + rng.IntN(255))
	}
	must(t, os.Remove(name)) // it is another cache's too
	must(t, os.WriteFile(name, b, 0o600))
}

// storedFile is one of the files that the test's agent has in the cache.
func storedFile(t *testing.T, rng *rand.Rand, dir string, index bool) string {
	names := slices.DeleteFunc(entriesOf(t, filepath.Join(dir, testAgent)), func(n string) bool {
		return n == lockName || n == usedName || n == indexName && !index
	})
	if len(names) == 0 {
		return filepath.Join(dir, testAgent, indexName)
	}
	// by size: the names are other ones in each run
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Compare(sizeOf(t, filepath.Join(dir, testAgent, a)), sizeOf(t, filepath.Join(dir, testAgent, b)))
	})
	return filepath.Join(dir, testAgent, names[rng.IntN(len(names))])
}

func sizeOf(t *testing.T, name string) int64 {
	st, err := os.Lstat(name)
	must(t, err)
	return st.Size()
}

func TestRandomChanges(t *testing.T) {
	seeds := uint64(100)
	if testing.Short() {
		seeds = 10
	}
	const beside = 4 // so many seeds at a time
	var mu sync.Mutex
	asked := map[string]int{} // files, by the state of the cache
	t.Run("seeds", func(t *testing.T) {
		for first := range uint64(beside) {
			t.Run(fmt.Sprint(first), func(t *testing.T) {
				t.Parallel()
				for seed := first; seed < seeds; seed += beside {
					n := randomChanges(t, seed)
					mu.Lock()
					for state, files := range n {
						asked[state] += files
					}
					mu.Unlock()
				}
			})
		}
	})
	t.Log("files asked for, by the cache's state:", asked)
	if asked["holes"] == 0 || asked["older"] == 0 || asked["damaged"] == 0 || asked["older"] >= asked["empty"] {
		t.Error("a state that made no difference: nothing was tried")
	}
}

// randomChanges is one folder that changes five times. After each time it is
// filled into its cache, and laid from that cache in five states; what each of
// them asked for is counted.
func randomChanges(t *testing.T, seed uint64) map[string]int {
	asked := map[string]int{}
	c := newChanging(t, seed)
	caches := t.TempDir()
	dirOf := func(name string) string { return filepath.Join(caches, name, "optio-save-cache", testCache) }
	door := seed%2 == 1
	kept := dirOf("kept")
	for round := range 5 {
		c.change()
		l := folderList(t, c.root)
		head := headFor(l)
		fresh := func(name string) string {
			must(t, os.RemoveAll(filepath.Join(caches, name)))
			return dirOf(name)
		}
		older := fresh("older")
		if round > 0 {
			cloneCache(t, kept, older)
		}
		// each session is with --cache or, for every other seed, at a door
		session := func(dir string, do func(args []string, head map[string]any)) {
			if !door {
				do([]string{"--cache", dir}, head)
				return
			}
			k := startKeepOn(t, here, dir, head)
			if !k.isReady {
				t.Fatal("keep is not ready:", k.stop())
			}
			do(k.args(), doorHead())
			k.end()
		}

		session(kept, func(args []string, head map[string]any) {
			if got := fillFrom(t, here, args, head, l, c.root); got.code != exitDone || !got.end.Kept {
				t.Fatalf("seed %d, round %d: fill: %s", seed, round, got.output)
			}
		})
		wantNothingUnnamed(t, fmt.Sprintf("seed %d, round %d, after a fill", seed, round), kept)

		full, holes, damaged := fresh("full"), fresh("holes"), fresh("damaged")
		for _, to := range []string{full, holes, damaged} {
			cloneCache(t, kept, to)
		}
		for range 1 + c.rng.IntN(2) {
			os.Remove(storedFile(t, c.rng, holes, false))
		}
		damageOne(t, c.rng, damaged)

		for _, state := range []struct{ name, dir string }{
			{"empty", fresh("empty")}, {"full", full}, {"holes", holes}, {"older", older}, {"damaged", damaged},
		} {
			what := fmt.Sprintf("seed %d, round %d, %s", seed, round, state.name)
			var got laid
			session(state.dir, func(args []string, head map[string]any) {
				got = layFrom(t, here, args, head, l, c.root)
			})
			if got.code != exitDone || got.end == nil || !got.end.Kept || got.end.CacheBytes+got.end.ServerBytes != contentsSize(l) {
				t.Fatalf("%s: exit %d, %+v %v", what, got.code, got.end, got.failed)
			}
			wantArchive(t, what, got.archive, l)
			if state.name == []string{"empty", "full", "holes", "older", "damaged"}[round] {
				wantUnpacked(t, what, got.archive, l)
			}
			switch must := map[string][]int{"empty": filesOf(l), "full": othersOf(l)}[state.name]; {
			case must != nil && !slices.Equal(got.asked, must), state.name == "full" && len(got.asked) != len(must):
				t.Fatalf("%s: asked for %v, not %v", what, got.asked, must)
			}
			asked[state.name] += len(got.asked) - len(othersOf(l))
			wantNothingUnnamed(t, what, state.dir)

			// what was given is kept: the next one asks for nothing
			if round == int(seed)%5 {
				session(state.dir, func(args []string, head map[string]any) {
					got = layFrom(t, here, args, head, l, c.root)
				})
				if len(got.asked) != len(othersOf(l)) {
					t.Fatalf("%s, once more: asked for %v", what, got.asked)
				}
				wantArchive(t, what+", once more", got.archive, l)
			}
		}
	}
	return asked
}

// stretches is every row of 8 bytes in what must not be read on the disk.
type stretches map[uint64]string

// add takes no row that repeats its first 4 bytes or fewer: random bytes unpack
// to such a row by chance, as one letter and "that again" is a few bits. A
// sealed file did so for 8 times the same letter once in some 500 files.
func (s stretches) add(t *testing.T, what string, secret []byte) {
	t.Helper()
	for i := 0; i+8 <= len(secret); i++ {
		row := secret[i : i+8]
		for n := 1; n <= 4; n++ {
			if bytes.Equal(row[n:], row[:8-n]) {
				t.Fatalf("%s: %q can be found by chance", what, row)
			}
		}
		s[binary.LittleEndian.Uint64(row)] = what
	}
}

// found says what of it can be read below dir, in a file or a file's name.
func (s stretches) found(t *testing.T, dir string) (all []string) {
	t.Helper()
	must(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, _ := filepath.Rel(dir, path)
		b := []byte(name)
		if d.Type().IsRegular() {
			contents, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			b = append(append(b, 0), contents...)
			// packed only is readable too: what can be unpacked from here on
			for from := range min(len(contents), 2*sealLen) {
				plain, _ := io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(contents[from:])), 1<<20))
				b = append(append(b, 0), plain...)
			}
		}
		for i := 0; i+8 <= len(b); i++ {
			if what, ok := s[binary.LittleEndian.Uint64(b[i:])]; ok {
				all = append(all, what+" in "+name)
				break
			}
		}
		return nil
	}))
	return all
}

// On the disk nobody finds a file's name, 8 bytes of any contents, a checksum or
// the key: not after a session, and not where one was killed.
func TestNothingReadable(t *testing.T) {
	var text strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&text, "line %d of a letter to nobody\n", i)
	}
	files := map[string]string{
		"private-letters/to-somebody.txt": text.String(), "holiday-pictures.bin": string(noise(1, 50_000)),
		// no zeros: the disk has those in a file whose room is set aside
		"all-the-same.dat": strings.Repeat("the same again, ", 5000), "short-note": "eight or a few more",
	}
	folder := tree(t, files)
	k := &killing{folder: folder, before: testCacheDir(t), list: folderList(t, folder)}
	k.head = headFor(k.list)

	secret := stretches{}
	for name, contents := range files {
		sum := sumOf(contents)
		secret.add(t, "contents", []byte(contents))
		secret.add(t, "a checksum", sum[:])
		secret.add(t, "a checksum", []byte(hex.EncodeToString(sum[:])))
		for step := range strings.SplitSeq(name, "/") {
			secret.add(t, "a name", []byte(step))
		}
	}
	secret.add(t, "the key", testKey)
	secret.add(t, "the key", []byte(hex.EncodeToString(testKey)))
	secret.add(t, "the key", []byte(base64.StdEncoding.EncodeToString(testKey)))
	secret.add(t, "the index", []byte(`"files":`))

	fill := func(dir string) {
		if got := fillFrom(t, here, []string{"--cache", dir}, k.head, k.list, folder); got.code != exitDone || !got.end.Kept {
			t.Fatal(got)
		}
	}
	look := func(when, dir string) {
		t.Helper()
		if all := secret.found(t, dir); len(all) > 0 {
			t.Errorf("%s: %q", when, all)
		}
	}
	filled := testCacheDir(t)
	fill(filled)
	look("after a fill", filled)
	laid := testCacheDir(t)
	if got := layFrom(t, here, []string{"--cache", laid}, k.head, k.list, folder); got.code != exitDone {
		t.Fatal(got.failed)
	}
	look("after a lay", laid)

	must(t, os.MkdirAll(k.before, 0o700))
	halves := 0
	for _, command := range []string{"fill", "lay"} {
		for at := 1; ; at++ {
			v := &victim{t: t, at: at}
			dir := k.die(t, command, v)
			if !v.killed {
				break
			}
			look(fmt.Sprintf("%s killed at change %d", command, at), dir)
			for name, size := range filesBelow(dir) {
				if strings.Contains(name, "n-") && size > 0 {
					halves++
				}
			}
		}
	}
	if halves < 2 {
		t.Error("no kill left a file that was being written: nothing was tried")
	}

	// that the looking finds something
	put(t, filepath.Join(filled, testAgent, "p-1"), "xxx"+text.String()[1000:1008]+"xxx")
	put(t, filepath.Join(filled, testAgent, "short-note"), "")
	var packed bytes.Buffer
	w, err := flate.NewWriter(&packed, flate.BestSpeed)
	must(t, err)
	w.Write([]byte(files["all-the-same.dat"]))
	must(t, w.Close())
	put(t, filepath.Join(filled, testAgent, "p-2"), string(noise(2, headLen))+packed.String()[:packed.Len()/2])
	if all := secret.found(t, filled); len(all) != 3 {
		t.Error("found", all)
	}
}
