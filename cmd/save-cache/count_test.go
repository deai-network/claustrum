package main

// The count that a session keeps: what lay in the cache for long is looked at
// once, and whatever changes there, by whomever, is seen all the same.

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// looks counts the files that are looked at.
func looks(t *testing.T) *int {
	n := new(int)
	swap(t, &blocksOf, func(st *unix.Stat_t) int64 { *n++; return st.Blocks })
	return n
}

func TestWhatLiesThereForLongIsLookedAtOnce(t *testing.T) {
	for name, agent := range map[string]string{"another agent's": agentNo(1), "its own": testAgent} {
		t.Run(name, func(t *testing.T) {
			dir := testCacheDir(t)
			c := mustOpen(t, dir, diskHead(testAgent))
			manyPacks(t, dir, agent, 300)
			n := looks(t)
			if use, err := c.makeRoom(nobody); err != nil || use.Used != 300*4096 {
				t.Fatal(use, err)
			}
			if *n < 300 {
				t.Fatal("only", *n, "looks at 300 files")
			}
			a := mustLock(t, c)
			for i := range 3 {
				*n = 0
				must(t, a.put(packName(), make([]byte, 5000), nobody))
				if *n > 20 {
					t.Errorf("put %d looks at %d files", i+1, *n)
				}
			}
			// the end looks at all of it again
			*n = 0
			if use, err := c.use(nobody); err != nil || use.Used != 300*4096+3*8192 || *n < 303 {
				t.Error(use, err, *n, "looks at the end")
			}
		})
	}
}

// Whatever another session does in a folder that is known shows at the next
// write: the limit holds, and room that was made is there.
func TestWhatAnotherSessionDoesIsSeen(t *testing.T) {
	dir := testCacheDir(t)
	h := diskHead(testAgent)
	h.Most = 100 * 4096
	c := mustOpen(t, dir, h)
	a := mustLock(t, c)
	// after the lock, whose making the folder's time would show
	other := mustLock(t, mustOpen(t, dir, diskHead(agentNo(1))))
	manyPacks(t, dir, agentNo(1), 90)
	must(t, a.put(packName(), make([]byte, 4096), nobody))

	theirs := packName()
	must(t, other.put(theirs, make([]byte, 9*4096), nobody))
	if err := a.put(packName(), make([]byte, 4096), nobody); !errors.Is(err, errNoRoom) {
		t.Fatal("above the limit:", err)
	}
	must(t, other.remove(theirs, nobody))
	must(t, a.put(packName(), make([]byte, 9*4096), nobody))
	if err := a.put(packName(), make([]byte, 4096), nobody); !errors.Is(err, errNoRoom) {
		t.Fatal("above the limit:", err)
	}
	other.close()
	// one that comes anew, and one that was removed and made again
	must(t, os.RemoveAll(filepath.Join(dir, agentNo(1))))
	must(t, a.put(packName(), make([]byte, 80*4096), nobody))
	mustLock(t, mustOpen(t, dir, diskHead(agentNo(1))))
	mustLock(t, mustOpen(t, dir, diskHead(agentNo(2))))
	manyPacks(t, dir, agentNo(1), 9)
	manyPacks(t, dir, agentNo(2), 1)
	if err := a.put(packName(), make([]byte, 4096), nobody); !errors.Is(err, errNoRoom) {
		t.Fatal("above the limit:", err)
	}
}

// A folder's time doesn't tell two changes within one tick of the clock apart,
// and some file systems tell a file's blocks late: what changed just now is
// looked at each time.
func TestWhatChangedJustNowIsNotBelieved(t *testing.T) {
	dir := testCacheDir(t)
	h := diskHead(testAgent)
	h.Most = 20 * 4096
	c := mustOpen(t, dir, h)
	a := mustLock(t, c)
	other := mustLock(t, mustOpen(t, dir, diskHead(agentNo(1))))
	must(t, other.put(packName(), make([]byte, 5*4096), nobody))
	must(t, a.put(packName(), make([]byte, 4096), nobody))
	// each file turns out to take three times as much
	swap(t, &blocksOf, func(st *unix.Stat_t) int64 { return 3 * st.Blocks })
	if err := a.put(packName(), make([]byte, 4096), nobody); !errors.Is(err, errNoRoom) {
		t.Fatal("above the limit:", err)
	}
}

// What lies deeper doesn't show in the agent's folder: such a one is looked at
// each time. The program makes none.
func TestFolderInAnAgentsFolderIsLookedAtEachTime(t *testing.T) {
	dir := testCacheDir(t)
	h := diskHead(testAgent)
	h.Most = 20 * 4096
	c := mustOpen(t, dir, h)
	a := mustLock(t, c)
	mustLock(t, mustOpen(t, dir, diskHead(agentNo(1))))
	manyPacks(t, dir, filepath.Join(agentNo(1), "deeper"), 5)
	manyPacks(t, dir, agentNo(1), 5) // and the folder's own time is old
	must(t, a.put(packName(), make([]byte, 4096), nobody))
	manyPacks(t, dir, filepath.Join(agentNo(1), "deeper"), 9)
	if err := a.put(packName(), make([]byte, 4096), nobody); !errors.Is(err, errNoRoom) {
		t.Fatal("above the limit:", err)
	}
}

// The end tells what is there, also where a file grew in its place, which no
// session does.
func TestTheEndBelievesNothing(t *testing.T) {
	dir := testCacheDir(t)
	c := mustOpen(t, dir, diskHead(testAgent))
	manyPacks(t, dir, agentNo(1), 5)
	if _, err := c.makeRoom(nobody); err != nil {
		t.Fatal(err)
	}
	name := entriesOf(t, filepath.Join(dir, agentNo(1)))[0]
	must(t, os.WriteFile(filepath.Join(dir, agentNo(1), name), make([]byte, 3*4096), 0o600))
	if use, err := c.use(nobody); err != nil || use.Used != 7*4096 {
		t.Fatal(use, err)
	}
}
