package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// agentNo is an agent's name for the tests of the disk.
func agentNo(n int) string { return fmt.Sprintf("%032x", n) }

// diskHead is a head without any limit; change what differs.
func diskHead(agent string) Head {
	return Head{Agent: agent, Limit: -1, Most: -1, Size: 1, SpareOwn: true}
}

func mustOpen(t testing.TB, dir string, h Head) *cache {
	t.Helper()
	c, err := openCache(dir, h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.close)
	return c
}

func mustLock(t testing.TB, c *cache) *agentDir {
	t.Helper()
	a, err := c.lockAgent(0, nobody)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	return a
}

// packName is a new pack's name.
func packName() string { return fmt.Sprintf("p-%016x%016x", rand.Uint64(), rand.Uint64()) }

// keepPacks puts packs of 40,960 bytes for an agent that was last used hours
// ago, without any limit.
func keepPacks(t *testing.T, dir, agent string, packs, hours int) {
	t.Helper()
	c := mustOpen(t, dir, diskHead(agent))
	a := mustLock(t, c)
	for range packs {
		if err := a.put(packName(), make([]byte, 40960), nobody); err != nil {
			t.Fatal(err)
		}
	}
	a.close()
	at := time.Now().Add(-time.Duration(hours) * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, agent, "used"), at, at); err != nil {
		t.Fatal(err)
	}
}

// agentsIn lists the agents that have files in the cache, and whatever else
// lies there but the lock.
func agentsIn(t *testing.T, dir string) (agents []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		files, _ := os.ReadDir(filepath.Join(dir, e.Name()))
		has := slices.ContainsFunc(files, func(f os.DirEntry) bool { return f.Name() != "lock" && f.Name() != "used" })
		if e.Name() != "lock" && (has || !isHex32(e.Name())) {
			agents = append(agents, e.Name())
		}
	}
	return agents
}

func wantAgents(t *testing.T, dir string, numbers ...int) {
	t.Helper()
	want := []string{}
	for _, n := range numbers {
		want = append(want, agentNo(n))
	}
	if got := agentsIn(t, dir); !slices.Equal(got, want) {
		t.Fatalf("in the cache: %v, not %v", got, want)
	}
}

func makeRoom(t *testing.T, dir string, h Head) Use {
	t.Helper()
	use, err := mustOpen(t, dir, h).makeRoom(nobody)
	if err != nil {
		t.Fatal(err)
	}
	return use
}

// background runs do in a goroutine that wait waits for.
func background(wait *sync.WaitGroup, do func()) {
	wait.Add(1)
	go func() {
		defer wait.Done()
		do()
	}()
}

// swap sets a variable of the program for the length of the test.
func swap[T any](t *testing.T, at *T, to T) {
	old := *at
	*at = to
	t.Cleanup(func() { *at = old })
}

// diskOf makes the disk one of size bytes on which only the cache lies.
func diskOf(t *testing.T, dir string, size int64) {
	swap(t, &statfs, func(_ int, st *unix.Statfs_t) error {
		*st = unix.Statfs_t{Bsize: 4096, Frsize: 1, Bavail: uint64(size - takenBelow(dir))}
		return nil
	})
}

// takenBelow counts as the plan says, apart from the program's own count.
func takenBelow(dir string) (sum int64) {
	for _, n := range filesBelow(dir) {
		sum += n
	}
	return sum
}

func filesBelow(dir string) map[string]int64 {
	files := map[string]int64{}
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		var st unix.Stat_t
		if unix.Lstat(path, &st) == nil {
			files[fmt.Sprint(st.Ino, st.Mtim, filepath.Base(path))] = max(st.Blocks*512, (st.Size+4095)/4096*4096)
		}
		return nil
	})
	return files
}

func TestPutReadNamesRemoveClear(t *testing.T) {
	dir := testCacheDir(t)
	c := mustOpen(t, dir, diskHead(testAgent))
	a := mustLock(t, c)
	pack := packName()
	for name, data := range map[string]string{"index": "first", pack: "pack"} {
		if err := a.put(name, []byte(data), nobody); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.put("index", []byte("second"), nobody); err != nil {
		t.Fatal(err)
	}
	if b, err := a.read("index"); err != nil || string(b) != "second" {
		t.Fatalf("%q %v", b, err)
	}
	if n, err := a.taken(); err != nil || n != 2*4096 {
		t.Fatal(n, err)
	}
	left := "n-" + pack[2:]
	os.WriteFile(filepath.Join(dir, testAgent, left), []byte("x"), 0o600)
	names, err := a.names()
	slices.Sort(names)
	if want := []string{"index", left, pack}; err != nil || !slices.Equal(names, want) {
		t.Fatal(names, err)
	}
	for range 2 { // what isn't there is removed already
		if err := a.remove(pack, nobody); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.read(pack); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for range 5 {
		if err := a.put(packName(), make([]byte, 9000), nobody); err != nil {
			t.Fatal(err)
		}
	}
	looked := 0
	swap(t, &blocksOf, func(st *unix.Stat_t) int64 { // the index goes before the first pack
		if st.Size == 9000 {
			looked++
			if _, err := os.Lstat(filepath.Join(dir, testAgent, "index")); err == nil {
				t.Error("an index that names what is gone")
			}
		}
		return st.Blocks
	})
	if err := a.clear(nobody); err != nil || looked != 5 {
		t.Fatal(looked, err)
	}
	if names, err := a.names(); err != nil || len(names) != 0 {
		t.Fatal(names, err)
	}
	if other, err := mustOpen(t, dir, diskHead(testAgent)).lockAgent(0, nobody); !errors.Is(err, errBusy) {
		t.Fatal("not held after clear:", other, err)
	}
	if err := a.put(pack, nil, nobody); err != nil {
		t.Fatal(err)
	}
	for path, mode := range map[string]os.FileMode{
		filepath.Dir(dir): 0o700, dir: 0o700, dir + "/lock": 0o600, dir + "/" + testAgent: 0o700,
		dir + "/" + testAgent + "/lock": 0o600, dir + "/" + testAgent + "/used": 0o600, dir + "/" + testAgent + "/" + pack: 0o600,
	} {
		if st, err := os.Lstat(path); err != nil || st.Mode().Perm() != mode {
			t.Error(filepath.Base(path), st, err)
		}
	}
}

func TestMarkUsedSetsTheTime(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, testAgent, 1, 5)
	a := mustLock(t, mustOpen(t, dir, diskHead(testAgent)))
	used := filepath.Join(dir, testAgent, "used")
	for _, before := range []func(){func() {}, func() { os.Remove(used) }} {
		before()
		if err := a.markUsed(nobody); err != nil {
			t.Fatal(err)
		}
		if st, err := os.Stat(used); err != nil || time.Since(st.ModTime()) > time.Minute || st.Size() != 0 {
			t.Fatal(st, err)
		}
	}
}

func TestUseCountsAndRemovesNothing(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 2, 1)
	keepPacks(t, dir, agentNo(2), 1, 1)
	mustLock(t, mustOpen(t, dir, diskHead(agentNo(3)))) // has nothing yet
	half := filepath.Join(dir, "x-"+agentNo(9))
	os.Mkdir(half, 0o700)
	os.WriteFile(filepath.Join(half, packName()), make([]byte, 5000), 0o600)
	h := diskHead(testAgent)
	h.Limit, h.Living = 1, []string{}
	use, err := mustOpen(t, dir, h).use(nobody)
	if want := (Use{Used: 3*40960 + 8192, Agents: 2}); err != nil || use != want {
		t.Fatal(use, err)
	}
	if _, err := os.Stat(half); err != nil {
		t.Fatal(err)
	}
}

func TestOldestAgentGoesFirstWhole(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 2, 3)
	keepPacks(t, dir, agentNo(2), 2, 9)
	keepPacks(t, dir, agentNo(3), 2, 6)
	h := diskHead(agentNo(4))
	h.Most = 6 * 40960
	c := mustOpen(t, dir, h)
	a := mustLock(t, c)
	if err := a.put(packName(), make([]byte, 40960), nobody); err != nil {
		t.Fatal(err)
	}
	wantAgents(t, dir, 1, 3, 4)
	if _, err := os.Stat(filepath.Join(dir, agentNo(2))); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("its folder is still there")
	}
	// the same by makeRoom
	h.Most = 3 * 40960
	if use := makeRoom(t, dir, h); use != (Use{Used: 3 * 40960, Agents: 2, Kept: true}) {
		t.Fatal(use)
	}
	wantAgents(t, dir, 1, 4)
}

func TestLockedAgentStays(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 2, 9)
	keepPacks(t, dir, agentNo(2), 2, 1)
	mustLock(t, mustOpen(t, dir, diskHead(agentNo(1))))
	h := diskHead(agentNo(3))
	h.Most, h.Living = 0, []string{}
	makeRoom(t, dir, h)
	wantAgents(t, dir, 1)
	// put meets the same: nothing more may go
	h.Most, h.Living = 2*40960+4096, nil
	a := mustLock(t, mustOpen(t, dir, h))
	if err := a.put(packName(), make([]byte, 40960), nobody); !errors.Is(err, errNoRoom) {
		t.Fatal(err)
	}
	wantAgents(t, dir, 1)
}

// A put that finds no room removes nobody in vain.
func TestNobodyGoesForWhatWouldNotFit(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 2, 9)
	keepPacks(t, dir, agentNo(2), 1, 1)
	mustLock(t, mustOpen(t, dir, diskHead(agentNo(1))))
	h := diskHead(agentNo(3))
	h.Most = 3 * 40960
	a := mustLock(t, mustOpen(t, dir, h))
	if err := a.put(packName(), make([]byte, 2*40960), nobody); !errors.Is(err, errNoRoom) {
		t.Fatal(err)
	}
	wantAgents(t, dir, 1, 2)
	if err := a.put(packName(), make([]byte, 40960), nobody); err != nil {
		t.Fatal(err)
	}
	wantAgents(t, dir, 1, 3)
}

func TestUnknownAgentsGo(t *testing.T) {
	dir := testCacheDir(t)
	for n := range 4 {
		keepPacks(t, dir, agentNo(n), 1, 1)
	}
	h := diskHead(agentNo(3))
	h.Living = []string{agentNo(1), agentNo(77)}
	if use := makeRoom(t, dir, h); use != (Use{Used: 2 * 40960, Agents: 2, Kept: true}) {
		t.Fatal(use)
	}
	wantAgents(t, dir, 1, 3) // the head's own agent lives
}

func TestTooManyLivingRemovesNone(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 1, 1)
	living := make([]string, maxLiving+1)
	for i := range living {
		living[i] = agentNo(100 + i)
	}
	for _, l := range []any{living, nil} {
		in := newInput().head(map[string]any{"v": 1, "living": l})
		code, out, _ := runCmd(in, "trim", "--cache", dir)
		if code != 0 || !strings.Contains(out, `"agents":1`) {
			t.Fatal(code, out)
		}
	}
	in := newInput().head(map[string]any{"v": 1, "living": living[1:]})
	if code, out, _ := runCmd(in, "trim", "--cache", dir); code != 0 || !strings.Contains(out, `"end":{"used":0,"agents":0,`) {
		t.Fatal(code, out)
	}
}

func TestBlocksThatSayNothingYetAreCounted(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 1, 1)
	h := diskHead(agentNo(2))
	h.Most = 2*40960 - 1
	a := mustLock(t, mustOpen(t, dir, h))
	mustLock(t, mustOpen(t, dir, diskHead(agentNo(1))))
	for _, blocks := range []int64{0, 40960 / 512} {
		swap(t, &blocksOf, func(*unix.Stat_t) int64 { return blocks })
		if err := a.put(packName(), make([]byte, 40000), nobody); !errors.Is(err, errNoRoom) {
			t.Fatal(blocks, err)
		}
	}
}

// Blocks beyond the size count too, also those that a write turns out to need.
func TestMoreBlocksThanBytesAreCounted(t *testing.T) {
	dir := testCacheDir(t)
	h := diskHead(testAgent)
	h.Most = 12288
	a := mustLock(t, mustOpen(t, dir, h))
	swap(t, &blocksOf, func(st *unix.Stat_t) int64 { return (st.Size + 4095) / 4096 * 16 })
	if err := a.put(packName(), make([]byte, 4096), nobody); err != nil {
		t.Fatal(err)
	}
	if n, err := a.taken(); err != nil || n != 8192 {
		t.Fatal(n, err)
	}
	if err := a.put(packName(), make([]byte, 4096), nobody); !errors.Is(err, errNoRoom) {
		t.Fatal(err)
	}
	if names, _ := a.names(); len(names) != 1 {
		t.Fatal(names)
	}
}

func TestLessThanTwoGigabytesFreeIsFull(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 1, 1)
	h := diskHead(agentNo(2))
	h.Free = defaultFree
	h.Most = 40960
	a := mustLock(t, mustOpen(t, dir, h))
	diskOf(t, dir, defaultFree+40960+4095)
	if err := a.put(packName(), make([]byte, 1), nobody); !errors.Is(err, errDiskFull) {
		t.Fatal(err)
	}
	wantAgents(t, dir, 1)
	diskOf(t, dir, defaultFree+40960+4096)
	if err := a.put(packName(), make([]byte, 1), nobody); err != nil {
		t.Fatal(err)
	}
	wantAgents(t, dir, 2)
}

// What the folder that comes needs isn't filled by the cache meanwhile.
func TestCacheLeavesTheFolderItsRoom(t *testing.T) {
	dir := testCacheDir(t)
	diskOf(t, dir, 200_000)
	h := diskHead(testAgent)
	h.Need, h.For, h.Free = 100_000, filepath.Dir(filepath.Dir(dir)), 50_000
	c := mustOpen(t, dir, h)
	if _, err := c.makeRoom(nobody); err != nil {
		t.Fatal(err)
	}
	a := mustLock(t, c)
	name := packName()
	if err := a.put(name, make([]byte, 40960), nobody); err != nil {
		t.Fatal(err)
	}
	if err := a.put(packName(), make([]byte, 12288), nobody); !errors.Is(err, errDiskFull) {
		t.Fatal(err)
	}
	if err := a.remove(name, nobody); err != nil {
		t.Fatal(err)
	}
	if err := a.put(packName(), make([]byte, 12288), nobody); err != nil {
		t.Fatal(err)
	}
}

// The disk itself refuses, before the first byte and in the middle: the child
// may write no file above 8 KiB.
func TestDiskFullWhileWritingLeavesNoPack(t *testing.T) {
	if dir := os.Getenv("SAVE_CACHE_SMALL_FILES"); dir != "" {
		c := mustOpen(t, dir, diskHead(testAgent))
		a := mustLock(t, c)
		if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: 8192, Max: 8192}); err != nil {
			t.Fatal(err)
		}
		old := fallocate
		for _, f := range []func(int, uint32, int64, int64) error{
			old, func(int, uint32, int64, int64) error { return unix.EOPNOTSUPP },
		} {
			fallocate = f
			if err := a.put(packName(), make([]byte, 100_000), nobody); !errors.Is(err, errDiskFull) {
				t.Error(err)
			}
			if names, err := a.names(); err != nil || len(names) != 0 {
				t.Error(names, err)
			}
		}
		return
	}
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 1, 1)
	cmd := exec.Command(os.Args[0], "-test.run=^TestDiskFullWhileWritingLeavesNoPack$")
	cmd.Env = append(os.Environ(), "SAVE_CACHE_SMALL_FILES="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wantAgents(t, dir, 1)
}

func TestFolderThatIsALinkOrNotOursIsRefused(t *testing.T) {
	refused := func(t *testing.T, dir, code string) {
		t.Helper()
		_, err := openCache(dir, diskHead(testAgent))
		var f *failure
		if !errors.As(err, &f) || f.Code != code || f.exit != exitNoCache || strings.Contains(f.Text, "/") {
			t.Fatal("open:", err)
		}
	}
	for level := range 3 { // the cache, the folder of all caches, the account's cache folder
		t.Run(strconv.Itoa(level), func(t *testing.T) {
			home, real := t.TempDir(), t.TempDir()
			dir := filepath.Join(home, ".cache", "optio-save-cache", testCache)
			link, rest := dir, "."
			for range level {
				rest = filepath.Join(filepath.Base(link), rest)
				link = filepath.Dir(link)
			}
			os.MkdirAll(filepath.Join(real, rest), 0o700)
			os.WriteFile(filepath.Join(real, rest, "mine"), nil, 0o600)
			os.MkdirAll(filepath.Dir(link), 0o700)
			if err := os.Symlink(real, link); err != nil {
				t.Fatal(err)
			}
			refused(t, dir, "not-ours")
			var f *failure
			if err := deleteCache(dir); !errors.As(err, &f) || f.Code != "not-ours" {
				t.Fatal("delete:", err)
			}
			if files, _ := os.ReadDir(filepath.Join(real, rest)); len(files) != 1 {
				t.Fatal("followed:", files)
			}
			if _, err := os.Lstat(link); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("a file", func(t *testing.T) {
		dir := testCacheDir(t)
		os.WriteFile(filepath.Dir(dir), nil, 0o600)
		refused(t, dir, "not-ours")
	})
	t.Run("somebody else's", func(t *testing.T) {
		dir := testCacheDir(t)
		keepPacks(t, dir, agentNo(1), 1, 1)
		swap(t, &ownUser, func() int { return os.Geteuid() + 1 })
		refused(t, dir, "not-ours")
		if err := deleteCache(dir); err == nil {
			t.Fatal("deleted")
		}
		wantAgents(t, dir, 1)
	})
	t.Run("not writable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes everywhere")
		}
		dir := testCacheDir(t)
		above := filepath.Dir(filepath.Dir(dir))
		os.Chmod(above, 0o500)
		defer os.Chmod(above, 0o700)
		refused(t, dir, "io")
	})
	t.Run("lock is a link", func(t *testing.T) {
		dir := testCacheDir(t)
		os.MkdirAll(dir, 0o700)
		target := filepath.Join(t.TempDir(), "x")
		os.Symlink(target, filepath.Join(dir, "lock"))
		refused(t, dir, "not-ours")
		if _, err := os.Lstat(target); err == nil {
			t.Fatal("followed")
		}
	})
	t.Run("agent is a link", func(t *testing.T) {
		dir := testCacheDir(t)
		c := mustOpen(t, dir, diskHead(testAgent))
		real := t.TempDir()
		os.Symlink(real, filepath.Join(dir, testAgent))
		var f *failure
		if _, err := c.lockAgent(0, nobody); !errors.As(err, &f) || f.Code != "not-ours" {
			t.Fatal(err)
		}
		if files, _ := os.ReadDir(real); len(files) != 0 {
			t.Fatal("followed")
		}
	})
	t.Run("ours but open to others is closed", func(t *testing.T) {
		dir := testCacheDir(t)
		os.MkdirAll(dir, 0o755)
		os.Chmod(dir, 0o755)
		mustOpen(t, dir, diskHead(testAgent))
		if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
			t.Fatal(st, err)
		}
	})
}

// wrongModes are modes that the program never gives a folder.
var wrongModes = []os.FileMode{0, 0o300, 0o400, 0o500, 0o777}

// setMode gives a folder a mode for the test, and lets it be removed after it.
func setMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	must(t, os.Chmod(path, mode))
	t.Cleanup(func() { os.Chmod(path, 0o700) })
}

func wantMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if st, err := os.Lstat(path); err != nil || st.Mode().Perm() != mode {
		t.Fatal(path, st.Mode(), err)
	}
}

// Whoever may not look into the cache may still be able to change the mode of a
// folder. That costs nobody the cache.
func TestFolderWithAnotherModeIsPutBack(t *testing.T) {
	half := "x-" + agentNo(7)
	for _, below := range []string{"..", ".", testAgent, agentNo(1), half} {
		for _, mode := range wrongModes {
			setup := func(t *testing.T) (dir, folder string) {
				dir = testCacheDir(t)
				keepPacks(t, dir, testAgent, 1, 1)
				keepPacks(t, dir, agentNo(1), 1, 2)
				must(t, os.Mkdir(filepath.Join(dir, half), 0o700))
				must(t, os.WriteFile(filepath.Join(dir, half, packName()), nil, 0o600))
				folder = filepath.Join(dir, below)
				setMode(t, folder, mode)
				return dir, folder
			}
			t.Run(fmt.Sprintf("%s %o", below, mode), func(t *testing.T) {
				dir, folder := setup(t)
				c := mustOpen(t, dir, diskHead(testAgent))
				use, err := c.makeRoom(nobody)
				if err != nil || use.Agents != 2 {
					t.Fatal(use, err)
				}
				a := mustLock(t, c)
				if names, err := a.names(); err != nil || len(names) != 1 {
					t.Fatal(names, err)
				}
				must(t, a.put(packName(), []byte("new"), nobody))
				if below == half {
					if _, err := os.Lstat(folder); !errors.Is(err, fs.ErrNotExist) {
						t.Fatal(err)
					}
				} else {
					wantMode(t, folder, 0o700)
				}
			})
			t.Run(fmt.Sprintf("%s %o, removed", below, mode), func(t *testing.T) {
				dir, _ := setup(t)
				h := diskHead(testAgent)
				h.Living = []string{testAgent}
				makeRoom(t, dir, h)
				if got := agentsIn(t, dir); !slices.Equal(got, []string{testAgent}) {
					t.Fatal(got)
				}
			})
			t.Run(fmt.Sprintf("%s %o, deleted", below, mode), func(t *testing.T) {
				dir, _ := setup(t)
				must(t, deleteCache(dir))
				if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestFolderWhoseModeChangesInASessionIsPutBack(t *testing.T) {
	for _, below := range []string{".", testAgent} {
		for _, mode := range wrongModes {
			for what, do := range map[string]func(*cache, *agentDir) error{
				"read":     func(_ *cache, a *agentDir) error { _, err := a.read("index"); return err },
				"names":    func(_ *cache, a *agentDir) error { _, err := a.names(); return err },
				"taken":    func(_ *cache, a *agentDir) error { _, err := a.taken(); return err },
				"put":      func(_ *cache, a *agentDir) error { return a.put(packName(), []byte("new"), nobody) },
				"remove":   func(_ *cache, a *agentDir) error { return a.remove("index", nobody) },
				"markUsed": func(_ *cache, a *agentDir) error { return a.markUsed(nobody) },
				"clear":    func(_ *cache, a *agentDir) error { return a.clear(nobody) },
				"use":      func(c *cache, _ *agentDir) error { _, err := c.use(nobody); return err },
			} {
				t.Run(fmt.Sprintf("%s %o %s", below, mode, what), func(t *testing.T) {
					dir := testCacheDir(t)
					c := mustOpen(t, dir, diskHead(testAgent))
					a := mustLock(t, c)
					must(t, a.put("index", []byte("old"), nobody))
					setMode(t, filepath.Join(dir, below), mode)
					must(t, do(c, a))
				})
			}
		}
	}
}

func TestFileWithAnotherModeIsPutBack(t *testing.T) {
	pack := packName()
	setup := func(t *testing.T) string {
		dir := testCacheDir(t)
		for _, agent := range []string{testAgent, agentNo(1)} {
			a := mustLock(t, mustOpen(t, dir, diskHead(agent)))
			must(t, a.put("index", []byte("old index"), nobody))
			must(t, a.put(pack, []byte("old pack"), nobody))
			a.close()
		}
		return dir
	}
	// everything that opens a file by its name
	work := func(c *cache, a *agentDir) error {
		for name, want := range map[string]string{"index": "old index", pack: "old pack"} {
			if b, err := a.read(name); err != nil || string(b) != want {
				return fmt.Errorf("%s: %q %w", name, b, err)
			}
		}
		if err := a.markUsed(nobody); err != nil {
			return err
		}
		if err := a.put("index", []byte("new"), nobody); err != nil {
			return err
		}
		_, err := c.use(nobody)
		return err
	}
	for _, file := range []string{"lock", testAgent + "/lock", testAgent + "/used", testAgent + "/index", testAgent + "/" + pack} {
		for _, mode := range []os.FileMode{0, 0o400} {
			t.Run(fmt.Sprintf("%s %o", file, mode), func(t *testing.T) {
				dir := setup(t)
				must(t, os.Chmod(filepath.Join(dir, file), mode))
				c := mustOpen(t, dir, diskHead(testAgent))
				if _, err := c.makeRoom(nobody); err != nil {
					t.Fatal(err)
				}
				must(t, work(c, mustLock(t, c)))
				// what could be read as it was needed nothing
				if !(mode == 0o400 && filepath.Base(file) == pack) {
					wantMode(t, filepath.Join(dir, file), 0o600)
				}
			})
			t.Run(fmt.Sprintf("%s %o in a session", file, mode), func(t *testing.T) {
				dir := setup(t)
				c := mustOpen(t, dir, diskHead(testAgent))
				a := mustLock(t, c)
				must(t, os.Chmod(filepath.Join(dir, file), mode))
				must(t, work(c, a))
			})
			t.Run(fmt.Sprintf("%s %o, deleted", file, mode), func(t *testing.T) {
				dir := setup(t)
				must(t, os.Chmod(filepath.Join(dir, file), mode))
				must(t, deleteCache(dir))
			})
		}
	}
	t.Run("another agent's lock 0, removed", func(t *testing.T) {
		dir := setup(t)
		must(t, os.Chmod(filepath.Join(dir, agentNo(1), "lock"), 0))
		h := diskHead(testAgent)
		h.Living = []string{testAgent}
		makeRoom(t, dir, h)
		if got := agentsIn(t, dir); !slices.Equal(got, []string{testAgent}) {
			t.Fatal(got)
		}
	})
}

// What isn't a plain file of the account's own with one name keeps its mode,
// and the answer is what it was.
func TestModeOfAFileThatIsNotTheProgramsStays(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens every file")
	}
	outside := func(t *testing.T) string {
		path := filepath.Join(t.TempDir(), "x")
		must(t, os.WriteFile(path, []byte("other"), 0o600))
		must(t, os.Chmod(path, 0))
		return path
	}
	for what, put := range map[string]func(t *testing.T, path string) (stays string){
		"a link": func(t *testing.T, path string) string {
			other := outside(t)
			must(t, os.Symlink(other, path))
			return other
		},
		"a file with two names": func(t *testing.T, path string) string {
			other := outside(t)
			must(t, os.Link(other, path))
			return other
		},
		"a folder": func(t *testing.T, path string) string {
			must(t, os.Mkdir(path, 0o700))
			setMode(t, path, 0)
			return path
		},
		"a pipe": func(t *testing.T, path string) string {
			must(t, unix.Mkfifo(path, 0))
			return path
		},
		"somebody else's": func(t *testing.T, path string) string {
			must(t, os.WriteFile(path, nil, 0o600))
			must(t, os.Chmod(path, 0))
			var other unix.Stat_t
			must(t, unix.Stat(path, &other))
			swap(t, &ownerOf, func(st *unix.Stat_t) int {
				if st.Ino == other.Ino {
					return os.Geteuid() + 1
				}
				return int(st.Uid)
			})
			return path
		},
	} {
		for _, file := range []string{"lock", testAgent + "/lock", testAgent + "/used", testAgent + "/index"} {
			t.Run(what+" as "+file, func(t *testing.T) {
				dir := testCacheDir(t)
				c := mustOpen(t, dir, diskHead(testAgent))
				a := mustLock(t, c)
				path := filepath.Join(dir, file)
				if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
					t.Fatal(err)
				}
				stays := put(t, path)
				var err error
				if file == testAgent+"/index" {
					_, err = a.read("index")
				} else {
					a.close()
					var again *cache
					if again, err = openCache(dir, diskHead(testAgent)); err == nil {
						defer again.close()
						_, err = again.lockAgent(0, nobody)
					}
				}
				if err == nil {
					t.Fatal("opened")
				}
				wantMode(t, stays, 0)
			})
		}
	}
}

func TestModeOfWhatIsNotTheProgramsStays(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens every folder")
	}
	code := func(t *testing.T, err error, want string) {
		t.Helper()
		var f *failure
		if !errors.As(err, &f) || f.Code != want {
			t.Fatal(err)
		}
	}
	session := func(dir string) error {
		c, err := openCache(dir, diskHead(testAgent))
		if err != nil {
			return err
		}
		defer c.close()
		a, err := c.lockAgent(0, nobody)
		if err == nil {
			a.close()
		}
		return err
	}
	for _, below := range []string{"..", ".", testAgent} {
		t.Run(below+" is a link", func(t *testing.T) {
			dir, real := testCacheDir(t), t.TempDir()
			link := filepath.Join(dir, below)
			must(t, os.MkdirAll(filepath.Dir(link), 0o700))
			must(t, os.Symlink(real, link))
			setMode(t, real, 0)
			code(t, session(dir), "not-ours")
			wantMode(t, real, 0)
		})
		t.Run(below+" is somebody else's", func(t *testing.T) {
			dir := testCacheDir(t)
			keepPacks(t, dir, testAgent, 1, 1)
			folder := filepath.Join(dir, below)
			var other unix.Stat_t
			must(t, unix.Stat(folder, &other))
			setMode(t, folder, 0)
			// the test can make no folder of another owner: this one passes for it
			swap(t, &ownerOf, func(st *unix.Stat_t) int {
				if st.Ino == other.Ino {
					return os.Geteuid() + 1
				}
				return int(st.Uid)
			})
			code(t, session(dir), "not-ours")
			wantMode(t, folder, 0)
		})
	}
	t.Run("another agent is a link", func(t *testing.T) {
		dir, real := testCacheDir(t), t.TempDir()
		c := mustOpen(t, dir, diskHead(testAgent))
		must(t, os.Symlink(real, filepath.Join(dir, agentNo(1))))
		setMode(t, real, 0)
		if _, err := c.makeRoom(nobody); err != nil {
			t.Fatal(err)
		}
		wantMode(t, real, 0)
	})
	t.Run("another agent is somebody else's", func(t *testing.T) {
		dir := testCacheDir(t)
		keepPacks(t, dir, agentNo(1), 1, 1)
		c := mustOpen(t, dir, diskHead(testAgent))
		folder := filepath.Join(dir, agentNo(1))
		setMode(t, folder, 0)
		swap(t, &ownerOf, func(*unix.Stat_t) int { return os.Geteuid() + 1 })
		_, err := c.makeRoom(nobody)
		code(t, err, "io")
		wantMode(t, folder, 0)
	})
	t.Run("the account's cache folder", func(t *testing.T) {
		dir := testCacheDir(t)
		keepPacks(t, dir, testAgent, 1, 1)
		accounts := filepath.Dir(filepath.Dir(dir))
		setMode(t, accounts, 0)
		code(t, session(dir), "io")
		wantMode(t, accounts, 0)
	})
}

func TestStoredLinkIsNotFollowed(t *testing.T) {
	dir := testCacheDir(t)
	a := mustLock(t, mustOpen(t, dir, diskHead(testAgent)))
	other := filepath.Join(t.TempDir(), "x")
	os.WriteFile(other, []byte("other"), 0o600)
	os.Symlink(other, filepath.Join(dir, testAgent, "index"))
	if b, err := a.read("index"); !errors.Is(err, errDamaged) {
		t.Fatalf("%q %v", b, err)
	}
	if err := a.put("index", []byte("new"), nobody); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(other); string(b) != "other" {
		t.Fatalf("%q", b)
	}
	if b, err := a.read("index"); err != nil || string(b) != "new" {
		t.Fatalf("%q %v", b, err)
	}
}

func TestDeleteRemovesOnlyThisCache(t *testing.T) {
	dir := testCacheDir(t)
	other := filepath.Join(filepath.Dir(dir), strings.Repeat("d5", 16))
	keepPacks(t, dir, agentNo(1), 2, 1)
	keepPacks(t, other, agentNo(1), 1, 1)
	os.WriteFile(filepath.Join(dir, "stray"), nil, 0o600)
	os.MkdirAll(filepath.Join(dir, "x-"+agentNo(5), "deep"), 0o700)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "x"), nil, 0o600)
	os.Symlink(outside, filepath.Join(dir, agentNo(1), "link"))
	for range 2 { // what isn't there is deleted already
		if code, out, _ := runCmd(strings.NewReader(""), "delete", "--cache", dir); code != 0 || out != `{"end":{}}`+"\n" {
			t.Fatal(code, out)
		}
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	wantAgents(t, other, 1)
	if _, err := os.Stat(filepath.Join(outside, "x")); err != nil {
		t.Fatal("followed:", err)
	}
	never := testCacheDir(t)
	if err := deleteCache(never); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Dir(never)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("delete made a folder")
	}
}

func TestDeletedStaysDeletedWhoeverWorksThere(t *testing.T) {
	dir := testCacheDir(t)
	c := mustOpen(t, dir, diskHead(testAgent))
	a := mustLock(t, c)
	if err := a.put("index", []byte("x"), nobody); err != nil {
		t.Fatal(err)
	}
	if err := deleteCache(dir); err != nil {
		t.Fatal(err)
	}
	old := func(when string) {
		t.Helper()
		for what, err := range map[string]error{
			"put": a.put("index", nil, nobody), "markUsed": a.markUsed(nobody), "remove": a.remove("index", nobody), "clear": a.clear(nobody),
			"makeRoom": func() error { _, err := c.makeRoom(nobody); return err }(),
			"use":      func() error { _, err := c.use(nobody); return err }(),
			"lock":     func() error { _, err := c.lockAgent(0, nobody); return err }(),
		} {
			if !errors.Is(err, errRemoved) {
				t.Error(when, what, err)
			}
		}
		if _, err := a.read("index"); !errors.Is(err, fs.ErrNotExist) {
			t.Error(when, "read", err)
		}
	}
	old("deleted")
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("made anew:", err)
	}
	mustOpen(t, dir, diskHead(testAgent))
	old("made anew by another")
	wantAgents(t, dir)
}

// The same when only the agent was removed: its old session, which the kernel
// still gives a lock, writes nothing beside the count.
func TestOldSessionOfARemovedAgentWritesNothing(t *testing.T) {
	dir := testCacheDir(t)
	a := mustLock(t, mustOpen(t, dir, diskHead(testAgent)))
	os.Rename(filepath.Join(dir, testAgent), filepath.Join(dir, "x-"+testAgent))
	mustLock(t, mustOpen(t, dir, diskHead(testAgent)))
	if err := a.put("index", nil, nobody); !errors.Is(err, errRemoved) {
		t.Fatal(err)
	}
}

func TestHalfRemovedAgentIsFinished(t *testing.T) {
	for _, by := range []string{"makeRoom", "put"} {
		dir := testCacheDir(t)
		h := diskHead(testAgent)
		h.Most = 40960
		c := mustOpen(t, dir, h)
		a := mustLock(t, c)
		half := filepath.Join(dir, "x-"+agentNo(7))
		os.Mkdir(half, 0o700)
		for range 3 {
			os.WriteFile(filepath.Join(half, packName()), make([]byte, 40960), 0o600)
		}
		var err error
		if by == "put" {
			err = a.put(packName(), make([]byte, 40960), nobody)
		} else {
			_, err = c.makeRoom(nobody)
		}
		if err != nil {
			t.Fatal(by, err)
		}
		if _, err := os.Lstat(half); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(by, err)
		}
	}
}

func TestBusyAgentIsWaitedFor(t *testing.T) {
	dir := testCacheDir(t)
	a := mustLock(t, mustOpen(t, dir, diskHead(testAgent)))
	c := mustOpen(t, dir, diskHead(testAgent))
	begin := time.Now()
	if _, err := c.lockAgent(100*time.Millisecond, nobody); !errors.Is(err, errBusy) || time.Since(begin) < 100*time.Millisecond {
		t.Fatal(err, time.Since(begin))
	}
	closed := make(chan struct{})
	go func() { time.Sleep(100 * time.Millisecond); a.close(); close(closed) }()
	b, err := c.lockAgent(10*time.Second, nobody)
	if err != nil {
		t.Fatal(err)
	}
	b.close()
	<-closed
}

// Agents are removed while others wait for their locks, and the cache is
// deleted while others wait for its lock: whoever has a lock has that of the
// folder that is there.
func TestLockOfARemovedAgentIsNotHeld(t *testing.T) {
	const rounds = 300
	t.Run("agent", func(t *testing.T) {
		dir := testCacheDir(t)
		var workers, remover sync.WaitGroup
		var holds, removed atomic.Int32
		stop := make(chan struct{})
		background(&remover, func() {
			h := diskHead(agentNo(1))
			h.Living = []string{}
			c := mustOpen(t, dir, h)
			for {
				select {
				case <-stop:
					return
				default:
				}
				if use, err := c.makeRoom(nobody); err != nil {
					t.Error(err)
				} else if use.Agents == 0 {
					removed.Add(1)
				}
			}
		})
		for range 3 {
			background(&workers, func() {
				c := mustOpen(t, dir, diskHead(testAgent))
				for range rounds {
					a, err := c.lockAgent(30*time.Second, nobody)
					if err != nil {
						t.Error(err)
						return
					}
					if holds.Add(1) != 1 {
						t.Error("held twice")
					}
					if err := a.put("index", []byte("x"), nobody); err != nil {
						t.Error(err)
					}
					if _, err := os.Stat(filepath.Join(dir, testAgent, "index")); err != nil {
						t.Error("written elsewhere:", err)
					}
					holds.Add(-1)
					a.close()
				}
			})
		}
		workers.Wait()
		close(stop)
		remover.Wait()
		if removed.Load() == 0 {
			t.Error("the agent was never removed: nothing was tried")
		}
	})
	t.Run("cache", func(t *testing.T) {
		dir := testCacheDir(t)
		var workers, deleter sync.WaitGroup
		var holds, done atomic.Int32
		stop := make(chan struct{})
		background(&deleter, func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := deleteCache(dir); err != nil {
					t.Error("delete:", err)
				}
			}
		})
		for range 3 {
			background(&workers, func() {
				for range rounds {
					c, err := openCache(dir, diskHead(testAgent))
					if err != nil {
						t.Error("open:", err)
						continue
					}
					err = c.locked(nobody, func() error {
						if holds.Add(1) != 1 {
							t.Error("held twice")
						}
						if _, err := os.Stat(filepath.Join(dir, "lock")); err != nil {
							t.Error("held after the deletion:", err)
						}
						done.Add(1)
						holds.Add(-1)
						return nil
					})
					if err != nil && !errors.Is(err, errRemoved) {
						t.Error(err)
					}
					c.close()
				}
			})
		}
		workers.Wait()
		close(stop)
		deleter.Wait()
		if done.Load() == 0 {
			t.Error("the lock was never held: nothing was tried")
		}
	})
}

func TestCacheThatIsHeldTooLongIsBusy(t *testing.T) {
	dir := testCacheDir(t)
	c := mustOpen(t, dir, diskHead(testAgent))
	a := mustLock(t, c)
	swap(t, &cacheWait, 50*time.Millisecond)
	swap(t, &aliveEvery, 0)
	f, err := os.Open(filepath.Join(dir, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	lives := 0
	err = a.put("index", nil, func() { lives++ })
	var busy *failure
	if !errors.As(err, &busy) || busy.Code != "busy" || lives == 0 {
		t.Fatal(err, lives)
	}
}

func TestNoLockIsNoCache(t *testing.T) {
	dir := testCacheDir(t)
	c := mustOpen(t, dir, diskHead(testAgent))
	swap(t, &flock, func(int, int) error { return unix.ENOLCK })
	_, err := c.makeRoom(nobody)
	var f *failure
	if !errors.As(err, &f) || f.Code != "no-lock" || f.exit != exitNoCache {
		t.Fatal(err)
	}
}

func TestNeedRemovesTheLongestUnusedUntilItIsFree(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 1, 3)
	keepPacks(t, dir, agentNo(2), 1, 9)
	keepPacks(t, dir, agentNo(3), 1, 6)
	diskOf(t, dir, 200_000)
	h := diskHead(agentNo(4))
	h.Need, h.Free, h.For = 60_000, 50_000, filepath.Join(filepath.Dir(dir), "not", "there", "yet")
	if use := makeRoom(t, dir, h); use.Used != 2*40960 || !use.Kept {
		t.Fatal(use)
	}
	wantAgents(t, dir, 1, 3)
	h.Need = 1 << 62 // as far as it goes, and no overflow
	h.Free = 1 << 62
	makeRoom(t, dir, h)
	wantAgents(t, dir)
}

func TestNeedOnAnotherDiskRemovesNothing(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 1, 3)
	diskOf(t, dir, 50_000)
	swap(t, &deviceOf, func(string) (uint64, error) { return 1 << 60, nil })
	h := diskHead(agentNo(4))
	h.Need, h.For = 1<<30, "/elsewhere"
	c := mustOpen(t, dir, h)
	if _, err := c.makeRoom(nobody); err != nil {
		t.Fatal(err)
	}
	wantAgents(t, dir, 1)
	if err := mustLock(t, c).put("index", nil, nobody); err != nil {
		t.Fatal(err)
	}
}

func TestOwnContentsAreSpared(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 1, 9)
	keepPacks(t, dir, agentNo(2), 1, 1)
	diskOf(t, dir, 100_000)
	h := diskHead(agentNo(1))
	h.Need, h.For, h.Most = 1<<30, dir, 0
	h.Size = 0 // a trim: how much it needs isn't told
	if use := makeRoom(t, dir, h); use != (Use{Used: 40960, Agents: 1, Kept: true}) {
		t.Fatal(use)
	}
	wantAgents(t, dir, 1)
	// but the size that somebody set holds; below it the agent is filled anew
	h.Limit = 40959
	if use := makeRoom(t, dir, h); use != (Use{Kept: true}) {
		t.Fatal(use)
	}
}

func TestOwnContentsGoLast(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 1, 9)
	keepPacks(t, dir, agentNo(2), 1, 1)
	diskOf(t, dir, 100_000)
	h := diskHead(agentNo(1))
	h.SpareOwn, h.For = false, dir
	h.Need = 40_000
	if use := makeRoom(t, dir, h); !use.Kept {
		t.Fatal(use)
	}
	wantAgents(t, dir, 1)
	h.Need = 90_000
	if use := makeRoom(t, dir, h); use != (Use{Why: "no-room"}) {
		t.Fatal(use)
	}
	wantAgents(t, dir)
}

func TestOneAgentsShareIsCappedAndTouchesNobody(t *testing.T) {
	dir := testCacheDir(t)
	swap(t, &blocksOf, func(st *unix.Stat_t) int64 { return st.Size * 2048 }) // a byte takes 1 MiB
	keepPacks(t, dir, agentNo(1), 0, 9)
	a1 := mustLock(t, mustOpen(t, dir, diskHead(agentNo(1))))
	if err := a1.put(packName(), make([]byte, 1), nobody); err != nil {
		t.Fatal(err)
	}
	a1.close()
	fill := func(agent string, size, limit, most int64) (n int, err error) {
		h := diskHead(agent)
		h.Size, h.Limit, h.Most = size<<20, limit<<20, most<<20
		a := mustLock(t, mustOpen(t, dir, h))
		defer a.close()
		for ; n < 1000; n++ {
			if err = a.put(packName(), make([]byte, 1), nobody); err != nil {
				return n, err
			}
		}
		return n, nil
	}
	// size + size/2 + 64 MiB
	if n, err := fill(agentNo(2), 20, 500, 400); n != 94 || !errors.Is(err, errNoRoom) {
		t.Fatal(n, err)
	}
	wantAgents(t, dir, 1, 2)
	// never above the limit
	if n, err := fill(agentNo(3), 40, 50, 1000); n != 50 || !errors.Is(err, errNoRoom) {
		t.Fatal(n, err)
	}
}

func TestTooLargeRemovesItsOwnAndNoOther(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 1, 9)
	keepPacks(t, dir, agentNo(2), 1, 1)
	h := diskHead(agentNo(2))
	h.Limit, h.Most, h.Size = 3*40960, 3*40960, 3*40960+1
	c := mustOpen(t, dir, h)
	use, err := c.makeRoom(nobody)
	if want := (Use{Used: 40960, Agents: 1, Why: "too-large"}); err != nil || use != want {
		t.Fatal(use, err)
	}
	a := mustLock(t, c)
	for _, name := range []string{packName(), "index"} {
		if err := a.put(name, []byte("x"), nobody); !errors.Is(err, errNoRoom) {
			t.Fatal(err)
		}
	}
	wantAgents(t, dir, 1)
}

func TestNoRoomIsNotTooLarge(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 1, 9)
	keepPacks(t, dir, agentNo(2), 1, 1)
	h := diskHead(agentNo(2))
	h.Limit, h.Most, h.Size = 5*40960, 2*40960+4096, 3*40960
	c := mustOpen(t, dir, h)
	if use, err := c.makeRoom(nobody); err != nil || use != (Use{Used: 2 * 40960, Agents: 2, Why: "no-room"}) {
		t.Fatal(use, err)
	}
	a := mustLock(t, c)
	if err := a.put(packName(), []byte("x"), nobody); !errors.Is(err, errNoRoom) {
		t.Fatal(err)
	}
	// what stays is named by an index: that may be written, within the limit
	if err := a.put("index", make([]byte, 4096), nobody); err != nil {
		t.Fatal(err)
	}
	if err := a.put("index", make([]byte, 4096), nobody); !errors.Is(err, errNoRoom) {
		t.Fatal(err)
	}
	a.close()
	wantAgents(t, dir, 1, 2)
	h.Most = 3 * 40960 // with room again it is filled
	c = mustOpen(t, dir, h)
	if use, err := c.makeRoom(nobody); err != nil || !use.Kept {
		t.Fatal(use, err)
	}
	if err := mustLock(t, c).put(packName(), make([]byte, 40960), nobody); err != nil {
		t.Fatal(err)
	}
	wantAgents(t, dir, 2)
}

// Signs of life come from the removals, not from each of a thousand files.
func TestSignsOfLifeWhileTheDiskMakesRoom(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 20, 9)
	h := diskHead(testAgent)
	h.Living = []string{}
	lives := 0
	swap(t, &aliveEvery, 0)
	if _, err := mustOpen(t, dir, h).makeRoom(func() { lives++ }); err != nil || lives < 20 {
		t.Fatal(lives, err)
	}
	// a kill between two of them never leaves a part of an agent under its name
	keepPacks(t, dir, agentNo(1), 20, 9)
	if _, err := mustOpen(t, dir, h).makeRoom(func() {
		if left := len(filesBelow(filepath.Join(dir, agentNo(1)))); left != 0 && left != 22 {
			t.Errorf("%d of its 22 files are left", left)
		}
	}); err != nil {
		t.Fatal(err)
	}
	keepPacks(t, dir, agentNo(1), 20, 9)
	lives = 0
	aliveEvery = time.Hour
	if _, err := mustOpen(t, dir, h).makeRoom(func() { lives++ }); err != nil || lives != 1 {
		t.Fatal(lives, err)
	}
}

func TestPutsOfSeveralGoroutines(t *testing.T) {
	dir := testCacheDir(t)
	h := diskHead(testAgent)
	h.Need, h.For = 1, dir
	c := mustOpen(t, dir, h)
	if _, err := c.makeRoom(nobody); err != nil {
		t.Fatal(err)
	}
	a := mustLock(t, c)
	var all sync.WaitGroup
	for range 4 {
		background(&all, func() {
			for range 20 {
				if err := a.put(packName(), make([]byte, 5000), nobody); err != nil {
					t.Error(err)
				}
			}
		})
	}
	all.Wait()
	if n, err := a.taken(); err != nil || n != 80*8192 {
		t.Fatal(n, err)
	}
}

const (
	momentMost   = 1 << 20
	momentAgents = 12
)

// momentWriter is one of the processes of TestLimitHoldsAtEveryMoment.
func momentWriter(t *testing.T, dir string) {
	// half of them believe a count of what stood still so long; the others look
	// at all that is there, as it is all new
	if rand.IntN(2) == 0 {
		settled = 20 * time.Millisecond
	}
	puts, stored := 0, 0
	for puts < 200 {
		h := diskHead(agentNo(rand.IntN(momentAgents)))
		h.Limit, h.Most, h.Size = momentMost, momentMost, momentMost
		c, err := openCache(dir, h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.makeRoom(nobody); err != nil {
			t.Fatal(err)
		}
		a, err := c.lockAgent(0, nobody)
		if errors.Is(err, errBusy) {
			c.close()
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		names, _ := a.names()
		for _, n := range names {
			if strings.HasPrefix(n, "n-") || rand.IntN(4) == 0 {
				a.remove(n, nobody)
			}
		}
		for range 1 + rand.IntN(20) {
			name := packName()
			if rand.IntN(8) == 0 {
				name = "index"
			}
			data := bytes.Repeat([]byte{1}, 1+rand.IntN(60_000))
			err := a.put(name, data, nobody)
			puts++
			if err == nil {
				stored++
				if b, err := a.read(name); err != nil || !bytes.Equal(b, data) {
					t.Fatal("not what was put:", err)
				}
			} else if !errors.Is(err, errNoRoom) {
				t.Fatal(err)
			}
		}
		a.markUsed(nobody)
		a.close()
		c.close()
	}
	fmt.Println("stored", stored)
}

func TestLimitHoldsAtEveryMoment(t *testing.T) {
	if dir := os.Getenv("SAVE_CACHE_MOMENT"); dir != "" {
		momentWriter(t, dir)
		return
	}
	for _, killed := range []bool{false, true} {
		t.Run(fmt.Sprintf("killed=%v", killed), func(t *testing.T) {
			dir := testCacheDir(t)
			mustOpen(t, dir, diskHead(testAgent))
			var writers sync.WaitGroup
			var stored atomic.Int32
			for range 8 {
				background(&writers, func() {
					for try := 0; ; try++ {
						cmd := exec.Command(os.Args[0], "-test.run=^TestLimitHoldsAtEveryMoment$")
						cmd.Env = append(os.Environ(), "SAVE_CACHE_MOMENT="+dir, "GOMAXPROCS=1")
						var out bytes.Buffer
						cmd.Stdout, cmd.Stderr = &out, &out
						if err := cmd.Start(); err != nil {
							t.Error(err)
							return
						}
						if killed && try < 8 {
							time.Sleep(time.Duration(20+rand.IntN(150)) * time.Millisecond)
							cmd.Process.Kill()
						}
						err := cmd.Wait()
						if err != nil && cmd.ProcessState.ExitCode() != -1 {
							t.Errorf("%v\n%s", err, out.Bytes())
							return
						}
						if err == nil && (!killed || try >= 8) {
							var n int32
							fmt.Sscanf(out.String(), "stored %d", &n)
							stored.Add(n)
							return
						}
					}
				})
			}
			stop := make(chan struct{})
			go func() { writers.Wait(); close(stop) }()
			// What two looks one after the other both see was there between them,
			// all at once: that much the cache took at that moment.
			looks, most := 0, int64(0)
			before := map[string]int64{}
			for running := true; running; looks++ {
				select {
				case <-stop:
					running = false
				default:
				}
				now, both := filesBelow(dir), int64(0)
				for f, n := range now {
					both += min(n, before[f])
				}
				before, most = now, max(most, both)
				if both > momentMost {
					t.Errorf("%d bytes, above the limit of %d", both, momentMost)
					break
				}
			}
			<-stop
			t.Logf("%d looks, at most %d of %d; %d stored", looks, most, momentMost, stored.Load())
			if most < momentMost/2 || stored.Load() < 100 {
				t.Error("never near the limit, or hardly anything stored: nothing was tried")
			}
			// whatever a kill left is cleaned by the next one
			h := diskHead(testAgent)
			h.Living = []string{}
			if use := makeRoom(t, dir, h); use.Used != 0 || takenBelow(dir) != 0 {
				t.Error("left:", use, filesBelow(dir))
			}
			wantAgents(t, dir)
		})
	}
}
