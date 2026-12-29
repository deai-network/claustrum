// oom_test.go: what a "container-oom" notice says of the kills: how many, and
// whether the container's own limit was reached, from its group's counters.

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type fakeGroups struct {
	t          *testing.T
	proc, root string
}

// newFakeGroups stands in for /proc and /sys/fs/cgroup.
func newFakeGroups(t *testing.T) *fakeGroups {
	dir := t.TempDir()
	c := &fakeGroups{t, filepath.Join(dir, "proc"), filepath.Join(dir, "cg")}
	oldProc, oldCgroup := procRoot, cgroupRoot
	procRoot, cgroupRoot = c.proc, c.root
	t.Cleanup(func() { procRoot, cgroupRoot = oldProc, oldCgroup })
	return c
}

func (c *fakeGroups) write(path, text string) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		c.t.Fatal(err)
	}
}

// group puts pid into the group /docker/<name>.
func (c *fakeGroups) group(pid int, name string) {
	c.write(filepath.Join(c.proc, fmt.Sprint(pid), "cgroup"), "0::/docker/"+name+"\n")
}

// counts: kills is memory.events' oom_kill (all below), own the local "oom".
func (c *fakeGroups) counts(name string, kills, own int) {
	dir := filepath.Join(c.root, "docker", name)
	c.write(filepath.Join(dir, "memory.events"), fmt.Sprintf("low 0\noom %d\noom_kill %d\n", kills, kills))
	c.write(filepath.Join(dir, "memory.events.local"), fmt.Sprintf("low 0\noom %d\noom_kill 0\n", own))
}

// oomGate is a watching gate with one container "db" of pid 41, and its id.
func oomGate(t *testing.T, every time.Duration) (*fakeDocker, *Gate, *fakeGroups, string) {
	oldEvery, oldRetry := oomEvery, retryEvery
	oomEvery, retryEvery = every, 10*time.Millisecond
	t.Cleanup(func() { oomEvery, retryEvery = oldEvery, oldRetry })
	groups := newFakeGroups(t)
	f := newFakeDocker(t)
	db := ofTask("db", 256)
	db.Pid = 41
	id := f.add(db)
	groups.group(41, id)
	groups.counts(id, 0, 0)
	g := newGate(f, &fakeLimiter{}, 4096)
	watching(t, g)
	return f, g, groups, id
}

func notes(t *testing.T, g *Gate, n int) []Note {
	t.Helper()
	eventually(t, fmt.Sprintf("%d notices", n), func() bool { return len(g.Notes.Since(0)) >= n })
	return g.Notes.Since(0)
}

func TestAnOomSaysWhoseLimitItWasAndHowMany(t *testing.T) {
	f, g, groups, id := oomGate(t, time.Millisecond)
	groups.counts(id, 1, 0)
	f.oom("db")
	got := notes(t, g, 1)[0]
	if got.Limit != "below" || got.Kills != 1 || got.ID != id {
		t.Fatalf("a group inside: %+v", got)
	}
	time.Sleep(5 * time.Millisecond)
	groups.counts(id, 4, 1)
	f.oom("db")
	if got = notes(t, g, 2)[1]; got.Limit != "own" || got.Kills != 3 {
		t.Fatalf("its own limit: %+v", got)
	}
}

func TestTheKillsWithinTheQuietTimeAreToldAfterIt(t *testing.T) {
	f, g, groups, id := oomGate(t, 200*time.Millisecond)
	groups.counts(id, 1, 1)
	f.oom("db")
	notes(t, g, 1)
	groups.counts(id, 5, 2)
	f.oom("db")
	f.oom("db")
	if got := notes(t, g, 2)[1]; got.Limit != "own" || got.Kills != 4 {
		t.Fatalf("the rest: %+v", got)
	}
	time.Sleep(500 * time.Millisecond)
	if all := g.Notes.Since(0); len(all) != 2 {
		t.Fatalf("told again with nothing new: %+v", all)
	}
}

func TestAnOomOfAGroupThatCanNotBeReadSaysNeither(t *testing.T) {
	f, g, _, id := oomGate(t, 100*time.Millisecond)
	f.set(id, func(c *fakeContainer) { c.Pid = 99 }) // no such process here
	f.oom("db")
	f.oom("db")
	for _, got := range notes(t, g, 2) {
		if got.Limit != "" || got.Kills != 0 || got.Name != "db" || got.MB != 256 {
			t.Fatalf("%+v", got)
		}
	}
}

func TestAProcessThatIsNotTheContainersIsNotRead(t *testing.T) {
	f, g, groups, id := oomGate(t, time.Millisecond)
	groups.group(41, "somebody-else") // a pid of another namespace
	groups.counts("somebody-else", 7, 7)
	f.oom("db")
	if got := notes(t, g, 1)[0]; got.Limit != "" || got.Kills != 0 || got.ID != id {
		t.Fatalf("%+v", got)
	}
}

func TestARestartedContainerCountsAnew(t *testing.T) {
	f, g, groups, id := oomGate(t, time.Millisecond)
	groups.counts(id, 3, 3)
	f.oom("db")
	notes(t, g, 1)
	f.with("db", func(c *fakeContainer) { f.emit("start", c) })
	time.Sleep(5 * time.Millisecond)
	groups.counts(id, 3, 0)
	f.oom("db")
	if got := notes(t, g, 2)[1]; got.Limit != "below" || got.Kills != 3 {
		t.Fatalf("%+v", got)
	}
}

// What was killed before the gate started is not counted.
func TestAGateThatStartsKnowsTheCountsOfWhatRuns(t *testing.T) {
	groups := newFakeGroups(t)
	f := newFakeDocker(t)
	db := ofTask("db", 256)
	db.Pid = 41
	id := f.add(db)
	groups.group(41, id)
	groups.counts(id, 5, 5)
	for _, ledger := range []*Ledger{NewLedger(4096, &fakeLimiter{}), nil} {
		g := newGate(f, &fakeLimiter{}, 4096)
		g.Ledger = ledger
		ctx, cancel := context.WithCancel(context.Background())
		stream, err := g.connect(ctx, func() error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { defer close(done); g.watch(ctx, stream) }()
		groups.counts(id, 6, 5)
		f.oom("db")
		got := notes(t, g, 1)[0]
		cancel()
		<-done
		if got.Limit != "below" || got.Kills != 1 {
			t.Fatalf("%+v", got)
		}
		groups.counts(id, 5, 5)
	}
}
