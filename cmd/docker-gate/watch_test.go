package main

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const mib = 1 << 20

// ofTask is a container of the task "v" that runs with mb.
func ofTask(name string, mb int) fakeContainer {
	return fakeContainer{Name: name, Status: "running", Memory: int64(mb) * mib,
		Labels: map[string]string{"optio.task": "v"}}
}

func newGate(f *fakeDocker, l *fakeLimiter, budget int) *Gate {
	return &Gate{Ledger: NewLedger(budget, l), Docker: NewDocker(f.socket), Label: "v", Upstream: f.socket, Notes: &Notes{}}
}

// watching runs the gate's watcher until the test ends.
func watching(t *testing.T, g *Gate) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := g.connect(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); g.watch(ctx, stream) }()
	t.Cleanup(func() { cancel(); <-done })
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never: " + what)
		}
	}
}

func heldNames(g *Gate) string {
	var n []string
	for _, h := range g.Ledger.Snapshot().Held {
		n = append(n, h.Name)
	}
	slices.Sort(n)
	return strings.Join(n, " ")
}

func kinds(n []Note) (out []string) {
	for _, x := range n {
		out = append(out, x.Kind+":"+x.Name)
	}
	return
}

func TestAStoppedContainerFreesItsShare(t *testing.T) {
	f, l := newFakeDocker(t), &fakeLimiter{}
	id := f.add(ofTask("db", 1024))
	g := newGate(f, l, 4096)
	watching(t, g)
	if l.agentMB() != 3072 {
		t.Fatalf("the running one is not counted: agent %d", l.agentMB())
	}
	f.stop(id)
	eventually(t, "the share is freed", func() bool { return l.agentMB() == 4096 && heldNames(g) == "" })
}

func TestARestartingContainerKeepsItsShare(t *testing.T) {
	f, l := newFakeDocker(t), &fakeLimiter{}
	id := f.add(ofTask("db", 1024))
	g := newGate(f, l, 4096)
	watching(t, g)
	f.die(id, true)
	eventually(t, "it runs again", func() bool { return f.get(id).RestartCount == 1 })
	time.Sleep(100 * time.Millisecond)
	if calls := l.calls(); slices.Max(calls) != 3072 {
		t.Fatalf("the agent's limit moved: %v", calls)
	}
}

func TestDockerRestartedCountsAnew(t *testing.T) {
	f, l := newFakeDocker(t), &fakeLimiter{}
	stays := ofTask("stays", 512)
	stays.Restart = "always"
	f.add(stays)
	f.add(ofTask("goes", 1024))
	g := newGate(f, l, 4096)
	watching(t, g)
	f.restartDaemon()
	eventually(t, "counted anew", func() bool { return heldNames(g) == "stays" && l.agentMB() == 3584 })
	// and the new stream is followed
	f.stop("stays")
	eventually(t, "freed", func() bool { return l.agentMB() == 4096 })
}

func TestWhatNoLongerFitsIsStoppedNewestFirst(t *testing.T) {
	f, l := newFakeDocker(t), &fakeLimiter{}
	g := newGate(f, l, 1024) // three of 256 fit
	watching(t, g)
	f.down()
	at := time.Now().Add(-time.Hour)
	for i, name := range []string{"e", "a", "d", "b", "c"} { // by age: a b c d e
		c := ofTask(name, 256)
		c.StartedAt = at.Add(time.Duration(name[0]) * time.Minute)
		c.ID = strings.Repeat(string(rune('1'+i)), 64)
		f.add(c)
	}
	f.up()
	eventually(t, "two are stopped", func() bool { return len(g.Notes.Since(0)) == 2 })
	eventually(t, "three hold", func() bool { return heldNames(g) == "a b c" })
	if got := kinds(g.Notes.Since(0)); !slices.Equal(got, []string{"container-stopped:e", "container-stopped:d"}) {
		t.Fatalf("notices %v", got)
	}
	if n := g.Notes.Since(0)[0]; n.MB != 256 {
		t.Fatalf("notice %+v", n)
	}
	if f.get("e").Status != "exited" || f.get("d").Status != "exited" || f.get("c").Status != "running" {
		t.Fatal("the wrong ones were stopped")
	}
}

func TestOneStartedBesideTheGateThatDoesNotFitIsStopped(t *testing.T) {
	f, l := newFakeDocker(t), &fakeLimiter{}
	c := ofTask("big", 4096)
	c.Status = "created"
	id := f.add(c)
	g := newGate(f, l, 4096)
	watching(t, g)
	f.start(id)
	eventually(t, "stopped", func() bool { return f.get(id).Status == "exited" })
	eventually(t, "told", func() bool {
		return slices.Equal(kinds(g.Notes.Since(0)), []string{"container-stopped:big"})
	})
}

func TestAStopThatFailsIsTriedAgain(t *testing.T) {
	old := retryEvery
	retryEvery = 20 * time.Millisecond
	t.Cleanup(func() { retryEvery = old })
	f, l := newFakeDocker(t), &fakeLimiter{}
	clear := f.fail("POST", "/containers/*/stop", 500, "boom")
	id := f.add(ofTask("big", 4096))
	g := newGate(f, l, 4096)
	watching(t, g)
	if len(g.Notes.Since(0)) != 0 {
		t.Fatal("told before it was stopped")
	}
	clear()
	eventually(t, "stopped", func() bool { return f.get(id).Status == "exited" && len(g.Notes.Since(0)) == 1 })
}

func TestAnOomIsToldOncePerContainerIn10Seconds(t *testing.T) {
	old := oomEvery
	oomEvery = 300 * time.Millisecond
	t.Cleanup(func() { oomEvery = old })
	f, l := newFakeDocker(t), &fakeLimiter{}
	f.add(ofTask("db", 256))
	f.add(ofTask("web", 512))
	g := newGate(f, l, 4096)
	watching(t, g)
	f.oom("db")
	f.oom("db")
	f.oom("web")
	eventually(t, "two notices", func() bool { return len(g.Notes.Since(0)) >= 2 })
	time.Sleep(400 * time.Millisecond)
	f.oom("db")
	eventually(t, "a third", func() bool { return len(g.Notes.Since(0)) >= 3 })
	want := []string{"container-oom:db", "container-oom:web", "container-oom:db"}
	if got := kinds(g.Notes.Since(0)); !slices.Equal(got, want) || g.Notes.Since(0)[1].MB != 512 {
		t.Fatalf("notices %v", g.Notes.Since(0))
	}
}

func TestWhatHappensWhileItCountsIsNotLost(t *testing.T) {
	f, l := newFakeDocker(t), &fakeLimiter{}
	f.add(ofTask("db", 1024))
	later := ofTask("later", 512)
	later.Status = "created"
	id := f.add(later)
	release := f.hold("GET", "/containers/*/json") // the list is out, the inspects wait
	g := newGate(f, l, 4096)
	go func() {
		for len(f.requestsTo("GET", "/containers/*/json")) == 0 {
			time.Sleep(time.Millisecond)
		}
		f.set(id, func(c *fakeContainer) { c.Status = "exited" })
		release()
		f.start(id) // the count may or may not see it; the stream does
	}()
	watching(t, g)
	eventually(t, "both count", func() bool { return heldNames(g) == "db later" && l.agentMB() == 2560 })
}

// meanwhile is a Docker whose answers are old when they arrive: between asking
// and telling, after runs.
type meanwhile struct {
	Docker
	after func()
}

func (m *meanwhile) Inspect(ctx context.Context, ref string) (*Container, error) {
	c, err := m.Docker.Inspect(ctx, ref)
	m.after()
	return c, err
}

func (m *meanwhile) Of(ctx context.Context, label string) ([]Container, error) {
	all, err := m.Docker.Of(ctx, label)
	m.after()
	return all, err
}

// An answer from before a start that has finished meanwhile frees nothing.
func TestAnAnswerOlderThanAStartFreesNothing(t *testing.T) {
	for _, ask := range []string{"inspect", "count"} {
		f, l := newFakeDocker(t), &fakeLimiter{}
		c := ofTask("db", 512)
		c.Status = "created"
		id := f.add(c)
		g := newGate(f, l, 4096)
		if ask == "count" { // held already: the list says it does not run
			g.Ledger.Seen(g.Ledger.Turn(), Held{ID: id, Name: "db", MB: 512, State: "running"}, true)
		}
		start := func() {
			claim, err := g.Ledger.Begin(id, "db", 512)
			if err != nil {
				t.Fatal(err)
			}
			f.start(id)
			claim.Done(true)
		}
		g.Docker = &meanwhile{g.Docker, start}
		if ask == "inspect" {
			g.Look(context.Background(), id)
		} else {
			ctx, cancel := context.WithCancel(context.Background())
			if _, err := g.connect(ctx, nil); err != nil {
				t.Fatal(err)
			}
			cancel()
		}
		if heldNames(g) != "db" || l.agentMB() != 3584 {
			t.Errorf("%s: held %q, agent %d", ask, heldNames(g), l.agentMB())
		}
	}
}

// An older "running" can't follow a newer "exited": one look at a time.
func TestOnlyOneLookAtATime(t *testing.T) {
	f, l := newFakeDocker(t), &fakeLimiter{}
	id := f.add(ofTask("db", 512))
	g := newGate(f, l, 4096)
	later := make(chan struct{})
	var first atomic.Bool
	g.Docker = &meanwhile{g.Docker, func() {
		if first.CompareAndSwap(false, true) { // the first answer, "running", is on its way
			f.stop(id)
			go func() { defer close(later); g.Look(context.Background(), id) }()
			select {
			case <-later:
			case <-time.After(200 * time.Millisecond):
			}
		}
	}}
	g.Look(context.Background(), id)
	<-later
	if heldNames(g) != "" || l.agentMB() != 4096 {
		t.Errorf("held %q, agent %d", heldNames(g), l.agentMB())
	}
}

func TestADockerThatHangsDoesNotHoldTheLookForEver(t *testing.T) {
	old := dockerWait
	dockerWait = 100 * time.Millisecond
	t.Cleanup(func() { dockerWait = old })
	f, l := newFakeDocker(t), &fakeLimiter{}
	id := f.add(ofTask("db", 512))
	g := newGate(f, l, 4096)
	release := f.hold("GET", "/containers/*/json")
	done := make(chan struct{})
	go func() { defer close(done); g.Look(context.Background(), id) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("still looking")
	}
	release()
	g.Look(context.Background(), id)
	if heldNames(g) != "db" {
		t.Error("held", heldNames(g))
	}
}

func TestOpeningTheEventStreamHasATimeLimit(t *testing.T) {
	old := dockerWait
	dockerWait = 200 * time.Millisecond
	t.Cleanup(func() { dockerWait = old })
	f, l := newFakeDocker(t), &fakeLimiter{}
	release := f.hold("GET", "/events")
	g := newGate(f, l, 4096)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := g.connect(ctx, nil); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("no error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("still opening")
	}
	release()
	// the limit is for the opening only: the stream lives on
	events, err := g.connect(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	f.add(ofTask("db", 256))
	f.stop("db")
	select {
	case _, open := <-events:
		if !open {
			t.Fatal("the stream was closed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no event")
	}
}

func TestExcessIsStoppedSideBySideAndInTheBackground(t *testing.T) {
	old := stopWait
	stopWait = 200 * time.Millisecond
	t.Cleanup(func() { stopWait = old })
	f, l := newFakeDocker(t), &fakeLimiter{}
	for _, name := range []string{"a", "b", "c"} {
		f.add(ofTask(name, 8192))
	}
	release := f.hold("POST", "/containers/*/stop")
	g := newGate(f, l, 4096)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	begin := time.Now()
	if _, err := g.connect(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(begin); took > 2*time.Second {
		t.Fatal("waited for the stops:", took)
	}
	stops := func() int { return len(f.requestsTo("POST", "/containers/*/stop")) }
	eventually(t, "all three are asked at once", func() bool { return stops() == 3 })
	// a look meanwhile neither asks again nor tells again
	g.Look(ctx, f.get("a").ID)
	if stops() != 3 {
		t.Error("asked again:", stops())
	}
	release()
	eventually(t, "all stopped", func() bool { return len(g.Notes.Since(0)) == 3 })
	if f.get("a").Status != "exited" || f.get("c").Status != "exited" {
		t.Error("not stopped")
	}
}
