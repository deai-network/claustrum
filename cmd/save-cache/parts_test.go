package main

// The program's parts on each other: the store on the real disk, and what only
// shows when both are there.

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// diskFill runs "fill" of the whole folder into the cache at dir, with head
// changed as said.
func diskFill(t *testing.T, dir, folder string, l *listBuilder, head map[string]any) filled {
	t.Helper()
	h := testHead()
	h["size"], h["parts"] = 100<<20, []map[string]any{{"at": ""}}
	for k, v := range head {
		h[k] = v
	}
	code, out, _ := runCmd(newInput().head(h).list(l.gz()), "fill", "--cache", dir, "--folder", folder)
	var line struct {
		End fillEnd `json:"end"`
	}
	if code == exitDone {
		must(t, json.Unmarshal([]byte(out), &line))
	}
	return filled{code, out, line.End}
}

// haveOnDisk says which of these contents the test's agent has in the cache.
func haveOnDisk(t *testing.T, dir string, contents ...string) []bool {
	t.Helper()
	h := diskHead(testAgent)
	h.Key, h.Size = testKey, 100<<20
	s, err := openStore(dir, h, nobody)
	must(t, err)
	var all []bool
	for _, c := range contents {
		var out bytes.Buffer
		err := s.Read(sumOf(c), nobody, &out)
		if err != nil && !errors.Is(err, ErrGone) {
			t.Fatal(err)
		}
		all = append(all, err == nil && out.String() == c)
	}
	finish(t, s)
	return all
}

// TestRewrittenAgentFits with the real disk.
func TestRewrittenAgentFitsOnTheDisk(t *testing.T) {
	const mb = 1 << 20
	old, stays, fresh := string(noise(1, 5*mb)), string(noise(2, mb)), string(noise(3, 5*mb))
	dir, folder := testCacheDir(t), tree(t, map[string]string{"rewritten": old, "stays": stays})
	keepPacks(t, dir, agentNo(1), 50, 9) // 2 MB
	limit := map[string]any{"limit": 10 * mb, "size": 6*mb + 100}
	if got := diskFill(t, dir, folder, listOf().file("rewritten", old).file("stays", stays), limit); !got.end.Kept {
		t.Fatal(got)
	}
	put(t, filepath.Join(folder, "rewritten"), fresh)
	got := diskFill(t, dir, folder, listOf().file("rewritten", fresh).file("stays", stays), limit)
	if got.code != exitDone || !got.end.Kept || got.end.Agents != 2 || got.end.ReadBytes != 5*mb || got.end.Used > 10*mb {
		t.Fatal(got)
	}
	if have := haveOnDisk(t, dir, fresh, stays, old); !slices.Equal(have, []bool{true, true, false}) {
		t.Fatal(have)
	}
}

// A disk that fills up before the shorter index is written is no failure: "fill"
// says that it kept nothing new, and why.
func TestFullDiskWhileDroppingIsAnEnd(t *testing.T) {
	real := statfs
	for _, door := range []bool{false, true} {
		statfs = real
		dir := testCacheDir(t)
		folder := tree(t, map[string]string{"a": "aaaa", "b": "bbbb"})
		if got := diskFill(t, dir, folder, listOf().file("a", "aaaa").file("b", "bbbb"), nil); !got.end.Kept {
			t.Fatal(got)
		}
		put(t, filepath.Join(folder, "c"), "cccc")
		swap(t, &statfs, func(_ int, st *unix.Statfs_t) error {
			*st = unix.Statfs_t{Bsize: 4096, Frsize: 4096}
			return nil
		})
		l := listOf().file("a", "aaaa").file("c", "cccc")
		var got filled
		if door {
			k := keepOn(t, dir, nil)
			got = k.fill(folder, l)
			k.end()
		} else {
			got = diskFill(t, dir, folder, l, nil)
		}
		if got.code != exitDone || got.end.Kept || got.end.Why != "disk-full" {
			t.Errorf("door %v: %+v", door, got)
		}
		if have := haveOnDisk(t, dir, "aaaa", "cccc"); !slices.Equal(have, []bool{true, false}) {
			t.Errorf("what is there, door %v: %v", door, have)
		}
	}
}

// Packs that fill the limit to its brim leave no room for the index: the newest
// pack of this session goes for it, and the older ones stay and are named.
func TestPacksToTheBrimLeaveRoomForTheIndex(t *testing.T) {
	// by the sizes alone: how many blocks a disk gives differs from time to time
	swap(t, &blocksOf, func(*unix.Stat_t) int64 { return 0 })
	a, b := string(noise(1, packSize)), string(noise(2, packSize))
	folder := tree(t, map[string]string{"a": a, "b": b})
	l := listOf().file("a", a).file("b", b)
	dir := testCacheDir(t)
	got := diskFill(t, dir, folder, l, nil)
	if !got.end.Kept {
		t.Fatal(got)
	}
	used := got.end.Used
	dir = testCacheDir(t)
	got = diskFill(t, dir, folder, l, map[string]any{"limit": used - 1, "size": used - 5000})
	if got.code != exitDone || got.end.Kept || got.end.Why != "no-room" {
		t.Fatal(got)
	}
	if have := haveOnDisk(t, dir, a, b); !slices.Equal(have, []bool{true, false}) {
		t.Fatal(have)
	}
}

// Another session makes something in the folder in the moment before the
// deletion's last step: then the deletion begins once more.
func TestDeleteBeginsAgainWhenSomethingCame(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 2, 1)
	came := 0
	real := unlinkAt
	swap(t, &unlinkAt, func(at int, name string, flags int) error {
		if name == testCache && came < 2 {
			came++
			put(t, filepath.Join(dir, strings.Repeat("b", 32), "used"), "")
		}
		return real(at, name, flags)
	})
	if code, out, _ := runCmd(strings.NewReader(""), "delete", "--cache", dir); code != exitDone || out != `{"end":{}}`+"\n" {
		t.Fatal(code, out)
	}
	if _, err := os.Lstat(dir); came != 2 || !errors.Is(err, os.ErrNotExist) {
		t.Fatal(came, err)
	}
}

// All agents of a machine that dials in share one cache: a client that has the
// token of one and takes no answers doesn't hold the others up.
func TestClientThatReadsNothingHoldsNoOtherAgentUp(t *testing.T) {
	swap(t, &doorTaken, 100*time.Millisecond)
	swap(t, &doorEvery, 0)
	swap(t, &aliveEvery, 0)
	swap(t, &cacheWait, 2*time.Second)
	dir := testCacheDir(t)
	k := keepOn(t, dir, nil)
	c, err := net.Dial("unix", k.socket)
	must(t, err)
	var talking sync.WaitGroup
	background(&talking, func() {
		writeFrame(c, doorToken, []byte(testToken))
		for i := 0; ; i++ {
			b := fmt.Sprint(i)
			for _, f := range []struct {
				typ     byte
				payload []byte
			}{{doorWrite, writeHead(sumOf(b), uint64(len(b)))}, {doorContent, []byte(b)}, {doorContentEnd, nil}, {doorDrop, nil}} {
				if writeFrame(c, f.typ, f.payload) != nil {
					return // hung up on
				}
			}
		}
	})
	h := diskHead(agentNo(2))
	h.Key, h.Size = testKey, 100<<20
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
		s, err := openStore(dir, h, nobody)
		if err != nil {
			t.Error(err)
			break
		}
		write(t, s, noise(rand.Uint64(), 1000))
		finish(t, s)
	}
	c.Close()
	talking.Wait()
	k.end()
}

// The same where contents for that client still wait when a later request of it
// makes room: the sign of life that is given then, with the cache's lock held,
// doesn't wait for them without end.
func TestContentsNobodyTakesHoldNoOtherAgentUp(t *testing.T) {
	swap(t, &doorTaken, 100*time.Millisecond)
	swap(t, &cacheWait, 3*time.Second)
	dir := testCacheDir(t)
	h := diskHead(testAgent)
	h.Key, h.Size = testKey, 100<<20
	s, err := openStore(dir, h, nobody)
	must(t, err)
	small := write(t, s, noise(1, 1000))
	wantRead(t, s, small, noise(1, 1000)) // its pack is open: reading it gives no sign of life
	big := noise(2, 6*packSize)           // so many packs that some are written before its end

	// a pipe holds nothing: whatever is sent waits for its reader
	client, far := net.Pipe()
	d := &door{token: []byte(testToken), done: make(chan struct{}), place: make(chan struct{}, 1),
		clients: map[net.Conn]bool{}, store: s}
	d.wg.Add(1)
	go d.client(far)
	hungUp := make(chan struct{})
	go func() {
		defer close(hungUp)
		writeFrame(client, doorToken, []byte(testToken))
		// both in one go, so that the first one's answer waits for the second's
		var both bytes.Buffer
		writeFrame(&both, doorRead, small[:])
		writeFrame(&both, doorWrite, writeHead(sumOf(string(big)), uint64(len(big))))
		client.Write(both.Bytes())
		for piece := range slices.Chunk(big, maxFrame) {
			if writeFrame(client, doorContent, piece) != nil {
				return
			}
		}
		t.Error("all of it was taken: no sign of life came while contents waited")
	}()
	h.Agent = agentNo(2)
	other := mustOpen(t, dir, h)
	for there := true; there; {
		if _, err := other.makeRoom(nobody); err != nil {
			t.Error("another agent:", err)
			break
		}
		select {
		case <-hungUp:
			there = false
		case <-time.After(10 * time.Millisecond):
		}
	}
	client.Close()
	<-hungUp
	d.wg.Wait()
	finish(t, s)
}

// before is a store that something happens to before its first call of a kind.
type before struct {
	Store
	read, write func()
}

func (b *before) Read(sum Sum, alive func(), w io.Writer) error {
	b.read()
	b.read = nobody
	return b.Store.Read(sum, alive, w)
}

func (b *before) Write(sum Sum, size int64, alive func(), r io.Reader) error {
	b.write()
	b.write = nobody
	return b.Store.Write(sum, size, alive, r)
}

// A cache that is deleted, or held by another for too long, while a "lay" is at
// work: it goes on without the cache.
func TestLayGoesOnWithoutTheCache(t *testing.T) {
	swap(t, &cacheWait, 200*time.Millisecond)
	folder := tree(t, map[string]string{"a": string(noise(1, 5_000_000)), "b": string(noise(2, 5_000_000)), "c": "small"})
	l := folderList(t, folder)
	for _, full := range []bool{false, true} {
		for _, what := range []string{"deleted", "held"} {
			dir := testCacheDir(t)
			args := []string{"--cache", dir}
			if full {
				fillFrom(t, here, args, headFor(l), l, folder)
			}
			happens := func() {
				if what == "deleted" {
					must(t, deleteCache(dir))
					return
				}
				fd, err := mustOpen(t, dir, diskHead(testAgent)).lock(false, nobody)
				must(t, err)
				t.Cleanup(func() { unix.Close(fd) })
			}
			real := storeFor
			storeFor = func(r *run, h Head, alive func()) (Store, error) {
				s, err := real(r, h, alive)
				return &before{s, happens, happens}, err
			}
			got := layFrom(t, here, args, headFor(l), l, folder)
			storeFor = real
			name := fmt.Sprintf("full %v, %s", full, what)
			if got.code != exitDone || got.end == nil {
				t.Errorf("%s: %d %v", name, got.code, got.failed)
				continue
			}
			wantArchive(t, name, got.archive, l)
			if !(full && what == "held") && (got.end.Kept || got.end.Why != "failed") {
				t.Errorf("%s: %+v", name, got.end)
			}
			if _, err := os.Lstat(dir); what == "deleted" && err == nil {
				t.Errorf("%s: the cache is there again", name)
			}
		}
	}
}

// Too many dead parts: the contents are filled anew, a little later when a member
// that sleeps has some there, which nobody can read again.
func TestFillingAnewSparesTheSleepingMember(t *testing.T) {
	smallFloor(t, 0)
	for _, door := range []bool{false, true} {
		for _, sleeps := range []string{"", "alone", "the same is awake"} {
			what := fmt.Sprintf("door %v, sleeps %q", door, sleeps)
			dir, folder := testCacheDir(t), t.TempDir()
			sleeping := string(noise(99, 300_000))
			awake := func(from uint64) *listBuilder {
				l := listOf()
				for i := range uint64(10) {
					// only the last one is rewritten, so there is room for it
					b := string(noise(from*(i/9)+i, 300_000))
					put(t, filepath.Join(folder, "awake", fmt.Sprint(i)), b)
					l.file(fmt.Sprint(i), b)
				}
				return l
			}
			put(t, filepath.Join(folder, "asleep", "f"), sleeping)
			fill := func(at any, l *listBuilder) fillEnd {
				t.Helper()
				head := testHead()
				head["size"] = 2_500_000 // they take 3.3 MB: above a quarter more, below 3/8
				args := []string{"--cache", dir}
				if door {
					k := keepOn(t, dir, map[string]any{"size": 2_500_000})
					defer k.end()
					args, head = k.args(), doorHead()
				}
				head["parts"] = []map[string]any{{"at": "awake"}, {"at": at}}
				in := newInput().head(head).list(l.gz()).list(listOf().file("f", sleeping).gz())
				code, out, _ := runCmd(in, append([]string{"fill", "--folder", folder}, args...)...)
				var line struct{ End fillEnd }
				if must(t, json.Unmarshal([]byte(out), &line)); code != exitDone || !line.End.Kept {
					t.Fatal(what, code, out)
				}
				return line.End
			}
			fill("asleep", awake(1000))
			l := awake(2000)
			at := any("asleep")
			if sleeps != "" {
				at = nil
			}
			if sleeps == "the same is awake" {
				put(t, filepath.Join(folder, "awake", "too"), sleeping)
				l.file("too", sleeping)
			}
			read := fill(at, l).ReadBytes
			// anew: also the file that was there already is read
			if anew := read >= 3_000_000; anew != (sleeps != "alone") {
				t.Errorf("%s: read %d", what, read)
			}
			if have := haveOnDisk(t, dir, sleeping); !have[0] {
				t.Errorf("%s: what it had is gone", what)
			}
		}
	}
}

// Whoever waits for a lock says that it is alive, whatever it needs the lock
// for: each lock here is held by another at first.
func TestEachWaitForALockSaysItIsAlive(t *testing.T) {
	swap(t, &aliveEvery, 0)
	smallFloor(t, 0)
	lives, before := 0, map[uint64]int{} // before: the lives when a lock was refused, by its file
	alive := func() { lives++ }
	step, refused := "", 0
	swap(t, &flock, func(fd, how int) error {
		var st unix.Stat_t
		must(t, unix.Fstat(fd, &st))
		then, waits := before[st.Ino]
		if !waits {
			before[st.Ino] = lives
			refused++
			return unix.EWOULDBLOCK
		}
		if lives == then {
			t.Errorf("%s: it waits in silence", step)
		}
		delete(before, st.Ino)
		return unix.Flock(fd, how)
	})
	dir := testCacheDir(t)
	a, b := noise(1, packSize), noise(2, packSize)
	h := diskHead(testAgent)
	h.Key, h.Size = testKey, 3*packSize
	session := func(what string, h Head, do func(s Store)) {
		t.Helper()
		step = what + ": open"
		s, err := openStore(dir, h, alive)
		must(t, err)
		step = what
		do(s)
		step = what + ": finish"
		_, err = s.Finish(alive)
		must(t, err)
	}
	put := func(s Store, contents []byte) Sum {
		t.Helper()
		sum := Sum(sha256.Sum256(contents))
		must(t, s.Write(sum, int64(len(contents)), alive, bytes.NewReader(contents)))
		return sum
	}
	session("write", h, func(s Store) { put(s, a); put(s, b) })
	must(t, os.WriteFile(filepath.Join(dir, testAgent, "n-"+testCache), []byte("left"), 0o600))
	session("a leftover, and drop", h, func(s Store) { must(t, s.Drop([]Sum{sumOf(string(a))}, false, alive)) })
	session("a file that is wrong", h, func(s Store) {
		if err := s.Write(sumOf("else"), packSize+1, alive, bytes.NewReader(b)); !errors.Is(err, ErrWrong) {
			t.Error(err)
		}
	})
	little := h
	little.Size = 1000
	session("drop anew", little, func(s Store) { must(t, s.Drop([]Sum{sumOf(string(a))}, true, alive)) })
	session("write again", h, func(s Store) { put(s, a) })
	for _, name := range entriesOf(t, filepath.Join(dir, testAgent)) {
		if strings.HasPrefix(name, "p-") {
			must(t, os.WriteFile(filepath.Join(dir, testAgent, name), []byte("damaged"), 0o600))
		}
	}
	session("a damaged pack", h, func(s Store) {
		if err := s.Read(sumOf(string(a)), alive, io.Discard); !errors.Is(err, ErrGone) {
			t.Error(err)
		}
	})
	must(t, os.WriteFile(filepath.Join(dir, testAgent, indexName), []byte("damaged"), 0o600))
	session("a damaged index", h, func(s Store) { put(s, b) })
	large := h
	large.Limit = 10
	session("too large", large, func(Store) {})
	if refused < 30 {
		t.Error("refused", refused)
	}
}

// A crew whose member sleeps for good, and one agent alone: half of the small
// files are rewritten each round, so each pack keeps something that lives and
// dead parts pile up. They never keep new contents out.
func TestDeadPartsNeverKeepNewContentsOut(t *testing.T) {
	// the bounds for 28 MB of files, all by half
	smallFloor(t, 32<<20)
	for _, sleeps := range []bool{true, false} {
		dir, folder := testCacheDir(t), t.TempDir()
		sleeping := string(noise(1<<23, 25_000))
		put(t, filepath.Join(folder, "asleep", "f"), sleeping)
		rng := rand.New(rand.NewPCG(1, 1))
		files := make([]string, 1500)
		anew := 0
		for round := range 14 {
			l := listOf()
			size := int64(len(sleeping))
			for i := range files {
				if round == 0 || rng.IntN(2) == 0 {
					files[i] = string(noise(uint64(i+len(files)*round), 9500))
					put(t, filepath.Join(folder, "awake", fmt.Sprint(i)), files[i])
				}
				l.file(fmt.Sprint(i), files[i])
				size += int64(len(files[i]))
			}
			h := testHead()
			h["size"] = size
			h["parts"] = []map[string]any{{"at": "awake"}, {"at": "asleep"}}
			if sleeps && round > 0 {
				h["parts"] = []map[string]any{{"at": "awake"}, {"at": nil}}
			}
			in := newInput().head(h).list(l.gz()).list(listOf().file("f", sleeping).gz())
			code, out, _ := runCmd(in, "fill", "--folder", folder, "--cache", dir)
			var line struct{ End fillEnd }
			must(t, json.Unmarshal([]byte(out), &line))
			if code != exitDone || !line.End.Kept {
				t.Errorf("sleeps %v, round %d: %s", sleeps, round, out)
			}
			if round > 0 && line.End.ReadBytes > size*9/10 {
				anew++
			}
		}
		if anew == 0 || anew > 4 {
			t.Errorf("sleeps %v: filled anew %d times", sleeps, anew)
		}
	}
}
