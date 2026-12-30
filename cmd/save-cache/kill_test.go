package main

// Kills. The program runs as a process of its own (this test's binary, see
// TestMain) and says when it has come to its n-th change of the disk; there it
// stands until the test kills it, and only it: each test kills the process that
// it started itself.

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// asProgram: this process is the program; the value is the change of the disk
// at which it stops, 0: none; -1: none, and it is as its users have it.
const asProgram = "SAVE_CACHE_STOPS_AT"

func TestMain(m *testing.M) {
	if at := os.Getenv(asProgram); at != "" {
		if n, _ := strconv.Atoi(at); n >= 0 {
			stopAt(n)
			indexEvery = 2 // so that an index comes between packs
		}
		main()
	}
	os.Exit(m.Run())
}

// stopAt makes the program stop before its n-th change of the disk. A write
// counts twice: before it, and when half of it is written.
func stopAt(n int) {
	came := 0
	here := func() bool { came++; return came == n }
	stop := func() {
		os.NewFile(3, "stopped").Write([]byte{1})
		time.Sleep(time.Hour)
	}
	writeTo = func(fd int, b []byte) (int, error) {
		if here() {
			stop()
		}
		if here() {
			unix.Write(fd, b[:len(b)/2])
			stop()
		}
		return unix.Write(fd, b)
	}
	renameAt = func(from int, name string, to int, new string) error {
		if here() {
			stop()
		}
		return unix.Renameat(from, name, to, new)
	}
	unlinkAt = func(at int, name string, flags int) error {
		if here() {
			stop()
		}
		return unix.Unlinkat(at, name, flags)
	}
}

// victim runs the program as a process and kills it.
type victim struct {
	t      *testing.T
	at     int           // kill it at this change of the disk; 0: not there
	after  time.Duration // kill it so long after its start; 0: not so
	killed bool
	ran    time.Duration
}

func (v *victim) run(args []string, stdin, stdout, back *os.File) int {
	stoppedR, stoppedW, err := os.Pipe()
	if err != nil {
		v.t.Error(err)
		return 1
	}
	defer stoppedR.Close()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d", asProgram, v.at), "GOMAXPROCS=2")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{stoppedW}
	if back != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, back)
	}
	began := time.Now()
	err = cmd.Start()
	stoppedW.Close()
	if err != nil {
		v.t.Error(err)
		return 1
	}
	if v.after > 0 {
		kill := time.AfterFunc(v.after, func() { cmd.Process.Kill() })
		defer kill.Stop()
	}
	// it has stopped, or it is at its end
	if n, _ := stoppedR.Read(make([]byte, 1)); n == 1 {
		cmd.Process.Kill()
	}
	cmd.Wait()
	v.ran = time.Since(began)
	status, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
	v.killed = status.Signaled() && status.Signal() == syscall.SIGKILL
	return cmd.ProcessState.ExitCode()
}

// killing is what the kills are tried on: the cache of a folder as it was, with
// another agent that is to go, and the folder as it is now.
type killing struct {
	folder string
	list   List
	head   map[string]any
	before string // the cache; each try has a copy
}

func newKilling(t *testing.T) *killing {
	big := noise(1, packSize+200_000)
	folder := tree(t, map[string]string{
		"conversation": string(big), "gone": string(noise(2, 300_000)), "changed": "as it was", "stays": "the same", "empty": "",
	})
	k := &killing{folder: folder, before: testCacheDir(t)}
	keepPacks(t, k.before, agentNo(1), 3, 5)
	l := folderList(t, folder)
	// two sessions, so that there are packs of which nothing stays, a part, or all
	if got := fillFrom(t, here, []string{"--cache", k.before}, headFor(l), l[:3], folder); !got.end.Kept {
		t.Fatal(got)
	}
	if got := fillFrom(t, here, []string{"--cache", k.before}, headFor(l), l, folder); !got.end.Kept {
		t.Fatal(got)
	}

	put(t, filepath.Join(folder, "conversation"), string(big)+"and more")
	put(t, filepath.Join(folder, "changed"), "as it is")
	put(t, filepath.Join(folder, "d", "new"), string(noise(3, packSize+100_000)))
	must(t, os.Remove(filepath.Join(folder, "gone")))
	must(t, os.Symlink("stays", filepath.Join(folder, "link")))
	k.list = folderList(t, folder)
	k.head = headFor(k.list)
	k.head["living"] = []string{testAgent}
	return k
}

// die runs one command on a copy of the cache under v, and gives the copy.
func (k *killing) die(t *testing.T, command string, v *victim) (dir string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "optio-save-cache", testCache)
	cloneCache(t, k.before, dir)
	args := []string{"--cache", dir}
	switch command {
	case "fill":
		fillFrom(t, v.run, args, k.head, k.list, k.folder)
	case "lay":
		if got := layFrom(t, v.run, args, k.head, k.list, k.folder); got.code == exitDone {
			wantArchive(t, "lay", got.archive, k.list)
		} else if isWhole(got.archive) && !v.killed {
			t.Error("a lay that failed wrote the archive's end")
		}
	case "keep":
		keep := startKeepOn(t, v.run, dir, k.head)
		if keep.isReady {
			// its clients end by themselves when it is gone
			got := layFrom(t, here, keep.args(), doorHead(), k.list, k.folder)
			if got.code == exitDone {
				wantArchive(t, "lay at the door", got.archive, k.list)
			} else if got.code != exitGivenUp || isWhole(got.archive) {
				t.Error("lay without its keep:", got.code, got.failed)
			}
			if f := fillFrom(t, here, keep.args(), doorHeadWithPart(), k.list, k.folder); f.code != exitDone && f.code != exitGivenUp {
				t.Error("fill without its keep:", f.code, f.output)
			}
		}
		keep.stop()
	case "client": // the folder half goes, "keep" stays
		keep := startKeepOn(t, here, dir, k.head)
		if !keep.isReady {
			t.Fatal("keep is not ready:", keep.stop())
		}
		layFrom(t, v.run, keep.args(), doorHead(), k.list, k.folder)
		keep.end()
	}
	return dir
}

func doorHeadWithPart() map[string]any {
	h := maps.Clone(doorHead())
	h["parts"] = []map[string]any{{"at": ""}}
	return h
}

// wantWell: after a kill the next "lay" is right and the next "fill" leaves
// nothing unnamed and everything there. fillFirst: the fill is the next one.
func (k *killing) wantWell(t *testing.T, what, dir string, fillFirst bool) {
	t.Helper()
	args := []string{"--cache", dir}
	lay := func(asks bool) {
		t.Helper()
		got := layFrom(t, here, args, k.head, k.list, k.folder)
		if got.code != exitDone || got.end == nil || !got.end.Kept || got.end.Agents != 1 {
			t.Fatalf("%s: the next lay: %d %+v %v", what, got.code, got.end, got.failed)
		}
		wantArchive(t, what, got.archive, k.list)
		wantNothingUnnamed(t, what, dir)
		for _, i := range got.asked {
			// what was there before the kill, and is still named, is there
			if name := k.list[i].Path; !asks || name == "stays" || name == "empty" {
				t.Fatalf("%s: it asks for %q", what, name)
			}
		}
	}
	if !fillFirst {
		lay(true)
	}
	got := fillFrom(t, here, args, k.head, k.list, k.folder)
	if got.code != exitDone || !got.end.Kept || got.end.Agents != 1 {
		t.Fatalf("%s: the next fill: %d %s", what, got.code, got.output)
	}
	wantNothingUnnamed(t, what, dir)
	lay(false)
}

// eachBeside runs do for each number below n, four at a time.
func eachBeside(t *testing.T, n int, do func(t *testing.T, i int)) {
	const beside = 4
	t.Run("all", func(t *testing.T) {
		for first := range beside {
			t.Run(fmt.Sprint(first), func(t *testing.T) {
				t.Parallel()
				for i := first; i < n; i += beside {
					do(t, i)
				}
			})
		}
	})
}

func TestKilledAnywhere(t *testing.T) {
	k := newKilling(t)
	for _, command := range []string{"fill", "lay", "keep"} {
		t.Run(command, func(t *testing.T) {
			// how many changes there are: until one that isn't reached
			var mu sync.Mutex
			killed, last := 0, 0
			eachBeside(t, 200, func(t *testing.T, i int) {
				mu.Lock()
				past := last > 0 && i > last
				mu.Unlock()
				if past {
					return
				}
				v := &victim{t: t, at: i + 1}
				dir := k.die(t, command, v)
				k.wantWell(t, fmt.Sprintf("%s killed at change %d", command, i+1), dir, i/2%2 == 0)
				must(t, os.RemoveAll(filepath.Dir(dir)))
				mu.Lock()
				defer mu.Unlock()
				if v.killed {
					killed++
				} else if last == 0 || i < last {
					last = i
				}
			})
			t.Log("killed at", killed, "changes of the disk")
			if last == 0 || killed < last || killed < 12 {
				t.Errorf("killed at %d, the first that isn't reached is %d", killed, last+1)
			}
		})
	}
	t.Run("random moments", func(t *testing.T) {
		moments := 200
		if testing.Short() {
			moments = 40
		}
		commands := []string{"fill", "lay", "keep", "client"}
		// how long each takes when nobody kills it
		takes := map[string]time.Duration{}
		for _, command := range commands {
			for range 3 {
				v := &victim{t: t}
				dir := k.die(t, command, v)
				takes[command] = max(takes[command], v.ran)
				k.wantWell(t, command+" that nobody killed", dir, true)
			}
		}
		var mu sync.Mutex
		killed := map[string]int{}
		eachBeside(t, moments, func(t *testing.T, i int) {
			command := commands[i%len(commands)]
			rng := rand.New(rand.NewPCG(uint64(i), 7))
			v := &victim{t: t, after: time.Duration(1 + rng.Int64N(int64(takes[command])))}
			dir := k.die(t, command, v)
			k.wantWell(t, fmt.Sprintf("%s killed after %v", command, v.after), dir, rng.IntN(2) == 0)
			must(t, os.RemoveAll(filepath.Dir(dir)))
			if v.killed {
				mu.Lock()
				killed[command]++
				mu.Unlock()
			}
		})
		t.Log("killed while they ran:", killed, "of", moments/len(commands), "each, which take", takes)
		for _, c := range commands {
			if killed[c] < moments/20 {
				t.Error(c, "was killed", killed[c], "times only")
			}
		}
	})
}
