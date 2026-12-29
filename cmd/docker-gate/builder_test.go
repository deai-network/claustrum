package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The names follow from the label alone: "v" is 4c94485e...
const (
	vBuilder   = "optio-4c94485e"
	vContainer = "buildx_buildkit_optio-4c94485e0"
	vVolume    = "buildx_buildkit_optio-4c94485e0_state"
)

func (f *fakeDocker) volumeNames() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n []string
	for _, v := range f.volumes {
		n = append(n, v.Name)
	}
	slices.Sort(n)
	return strings.Join(n, " ")
}

func (f *fakeDocker) addVolume(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumes = append(f.volumes, &fakeNetwork{ID: fakeID(), Name: name})
}

func write(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestStartMakesTheBuildersFolderAndNamesBoth(t *testing.T) {
	e := newEnv(t)
	b := e.o.Dir + "-buildx"
	m := e.mustStart()
	if m["builder"] != vBuilder || m["buildxConfig"] != b {
		t.Fatal(m)
	}
	if fi, err := os.Lstat(b); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatal(fi, err)
	}
	write(t, b+"/entry")
	e.o.Keep = true
	if m := e.mustStart(); m["builder"] != vBuilder || !exists(b+"/entry") {
		t.Error("with --keep the folder stays as it is", m)
	}
	e.o.Keep = false
	e.f.addVolume(vVolume)
	if m := e.mustStart(); m["builder"] != vBuilder || exists(b+"/entry") || !exists(b) {
		t.Error("a left folder is emptied", m)
	}
	if e.f.volumeNames() != "" {
		t.Error("the left volume stays:", e.f.volumeNames())
	}
}

func TestStartWithoutAFolderForTheBuilderGivesNone(t *testing.T) {
	e := newEnv(t)
	elsewhere := shortDir(t)
	write(t, elsewhere+"/mine")
	if err := os.Symlink(elsewhere, e.o.Dir+"-buildx"); err != nil {
		t.Fatal(err)
	}
	m := e.mustStart()
	if _, has := m["builder"]; has || m["buildxConfig"] != nil {
		t.Error(m)
	}
	if !exists(elsewhere + "/mine") {
		t.Error("what the link names was touched")
	}
}

// left puts what a builder leaves: container, volume, folder; and things of
// others that have to stay.
func left(t *testing.T) (f *fakeDocker, rec, folder, outside string) {
	t.Helper()
	f = newFakeDocker(t)
	rec = record(t, f)
	r, err := readRecord(rec)
	if err != nil {
		t.Fatal(err)
	}
	f.add(ofTask(vContainer, 256))
	f.addVolume(vVolume)
	f.addVolume("buildx_buildkit_default_state")
	f.addVolume(vVolume + "2")
	outside = shortDir(t) + "/mine"
	write(t, outside)
	folder = r.Dir + "-buildx"
	if err := os.MkdirAll(folder+"/instances", 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, folder+"/instances/n")
	if err := os.Symlink(filepath.Dir(outside), folder+"/link"); err != nil {
		t.Fatal(err)
	}
	return f, rec, folder, outside
}

func endNow(t *testing.T, rec string) EndAnswer {
	t.Helper()
	a, err := End(rec, 0, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return a.(EndAnswer)
}

func TestEndRemovesTheBuildersVolumeAndFolder(t *testing.T) {
	f, rec, folder, outside := left(t)
	a := endNow(t, rec)
	if !slices.Equal(a.Ended, []string{vContainer}) || len(a.Left) != 0 {
		t.Fatal(a)
	}
	if got := f.volumeNames(); got != "buildx_buildkit_default_state "+vVolume+"2" {
		t.Error("volumes:", got)
	}
	if exists(folder) || !exists(outside) || exists(rec) {
		t.Error("folder", exists(folder), "outside", exists(outside), "record", exists(rec))
	}
}

func TestEndWithTheBuildersVolumeAndFolderGoneAlready(t *testing.T) {
	f := newFakeDocker(t)
	rec := record(t, f)
	if a := endNow(t, rec); len(a.Left) != 0 || exists(rec) {
		t.Fatal(a)
	}
}

func TestEndNamesTheVolumeThatStays(t *testing.T) {
	f, rec, _, _ := left(t)
	f.fail("DELETE", "/volumes/*", 409, "volume is in use")
	a := endNow(t, rec)
	if !slices.Equal(a.Left, []string{vVolume}) || !exists(rec) {
		t.Fatal(a, exists(rec))
	}
}

func builderGate(t *testing.T) (*fakeDocker, *Gate, string) {
	t.Helper()
	f := newFakeDocker(t)
	id := f.add(ofTask(vContainer, 256))
	g := newGate(f, &fakeLimiter{use: 100, agent: 4096}, 4096)
	if _, err := g.count(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	return f, g, id
}

func stops(f *fakeDocker) int { return len(f.requestsTo("POST", "/containers/*/stop")) }

func TestABuilderWithoutAnExecAtFiveLooksIsStopped(t *testing.T) {
	f, g, id := builderGate(t)
	var idle idleLooks
	for range 4 {
		g.lookIdle(context.Background(), &idle)
	}
	if stops(f) != 0 {
		t.Fatal("stopped too early")
	}
	g.lookIdle(context.Background(), &idle)
	if stops(f) != 1 || holdsShare(f.get(id).Status) || heldNames(g) != "" {
		t.Fatal(stops(f), f.get(id).Status, heldNames(g))
	}
}

func TestAnExecInBetweenStartsTheCountAnew(t *testing.T) {
	f, g, id := builderGate(t)
	var idle idleLooks
	look := func(n int) {
		for range n {
			g.lookIdle(context.Background(), &idle)
		}
	}
	look(4)
	f.set(id, func(c *fakeContainer) { c.ExecIDs = []string{"e"} })
	look(1)
	f.set(id, func(c *fakeContainer) { c.ExecIDs = nil })
	look(4)
	if stops(f) != 0 {
		t.Fatal("stopped")
	}
	look(1)
	if stops(f) != 1 {
		t.Fatal("not stopped")
	}
}

func TestAnExecThatAppearsBeforeTheLockKeepsTheBuilder(t *testing.T) {
	f, g, id := builderGate(t)
	var idle idleLooks
	for range 4 {
		g.lookIdle(context.Background(), &idle)
	}
	release := g.hold(id) // as a start through the gate does
	done := make(chan struct{})
	go func() { defer close(done); g.lookIdle(context.Background(), &idle) }()
	eventually(t, "the look waits for the lock", func() bool {
		g.busyMu.Lock()
		defer g.busyMu.Unlock()
		return g.busy[id].waiting == 2
	})
	f.set(id, func(c *fakeContainer) { c.ExecIDs = []string{"e"} })
	release()
	<-done
	if stops(f) != 0 {
		t.Fatal("stopped while a build runs")
	}
}

func TestOnlyTheTasksOwnBuilderIsStoppedWhenIdle(t *testing.T) {
	f := newFakeDocker(t)
	f.add(ofTask("buildx_buildkit_mine0", 256))
	f.add(ofTask("db", 256))
	other := ofTask(vContainer, 256) // the name, but not made by this task
	other.Labels = map[string]string{"optio.task": "w"}
	f.add(other)
	g := newGate(f, &fakeLimiter{use: 100, agent: 4096}, 4096)
	if _, err := g.count(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	var idle idleLooks
	for range 12 {
		g.lookIdle(context.Background(), &idle)
	}
	if stops(f) != 0 {
		t.Fatal("stopped")
	}
}

func TestServeStopsItsIdleBuilder(t *testing.T) {
	e := newEnv(t)
	e.o.IdleEvery = 20 * time.Millisecond
	e.mustStart()
	b := ofTask(vContainer, 256)
	id := e.f.add(b)
	e.f.start(id) // the event makes the gate count it
	eventually(t, "the builder is stopped", func() bool { return !holdsShare(e.f.get(id).Status) })
}

func TestTheNoRoomTextNamesWhatTheBuilderHolds(t *testing.T) {
	l, _ := newTestLedger(1024, 0)
	l.builder = vContainer
	take(t, l, "a", 256)
	_, err := l.Begin("b", "web", 700)
	if got := refused(t, err, "no-room").Text; strings.Contains(got, "builder") {
		t.Error(got)
	}
	c, err := l.Begin("bid", vContainer, 256)
	if err != nil {
		t.Fatal(err)
	}
	c.Done(true)
	_, err = l.Begin("b", "web", 700)
	want := "containers hold 512 MB, the agent and its programs use 0 MB. The image builder holds 256 MB of it; " +
		"`docker buildx stop` frees them. Name a smaller limit"
	if got := refused(t, err, "no-room").Text; !strings.Contains(got, want) {
		t.Error(got)
	}
}

func TestARefusedUpdateSpeaksOfTheChange(t *testing.T) {
	l, _ := newTestLedger(1024, 0)
	take(t, l, "a", 32)
	_, err := l.Begin("a", "db", 900)
	want := "optio: this change doesn't fit: the container would need 900 MB, but only 768 MB of this task's " +
		"memory budget (1024 MB) are free for it: other containers hold 0 MB, the agent and its programs use 0 MB. " +
		"Name a smaller limit with --memory, or stop another container. The container keeps the limit it has."
	if got := refused(t, err, "no-room").Text; got != want {
		t.Errorf("text:\n%s", got)
	}
}

func TestTheLegacyBuildRefusalPointsToTheBuilder(t *testing.T) {
	h := newTestGate(t)
	for _, p := range []string{"/build?t=x", "/session", "/grpc"} {
		h.refused(h.do("POST", p, ""), "optio: Docker's own builder can't be limited, so it can't be used in this "+
			"task. Where the task has an image builder of its own, `docker build` works with it: leave "+
			"DOCKER_BUILDKIT and BUILDX_BUILDER as they are. A task has none without the buildx plugin, or where "+
			"the operator has switched it off (OPTIO_DOCKER_BUILDER_IMAGE).")
	}
}
