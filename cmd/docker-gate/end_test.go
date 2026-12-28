package main

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestEndByTheRecordAloneAfterAReboot(t *testing.T) {
	e := newEnv(t)
	e.mustStart()
	kill(e.pid())
	os.RemoveAll(e.o.Dir) // /tmp is empty
	back := ofTask("db", 1024)
	back.Restart = "always"
	e.f.add(back)
	stopped := ofTask("old", 256)
	stopped.Status = "exited"
	e.f.add(stopped)
	m := e.run("end", "--record", e.o.Record, "--grace-s", "3", "--limit-s", "10")
	if m["ok"] != true || !slices.Equal(ended(m), []string{"db", "old"}) || len(m["left"].([]any)) != 0 {
		t.Fatal(m)
	}
	if e.f.get("db").Status != "" || e.f.get("old").Status != "" {
		t.Error("still there")
	}
	stop := e.f.requestsTo("POST", "/containers/*/stop")
	if len(stop) != 1 || stop[0].Query.Get("t") != "3" {
		t.Error("stops", len(stop))
	}
	if _, err := os.Stat(e.o.Record); !os.IsNotExist(err) {
		t.Error("the record stays", err)
	}
	// and once more: nothing to do
	if m := e.run("end", "--record", e.o.Record, "--grace-s", "0", "--limit-s", "2"); m["ok"] != true || len(ended(m)) != 0 {
		t.Error(m)
	}
}

func TestEndEndsTheGateFirstAndRemovesItsFolder(t *testing.T) {
	e, pid := crashed(t)
	m := e.run("end", "--record", e.o.Record, "--grace-s", "0", "--limit-s", "10")
	if m["ok"] != true || !slices.Equal(ended(m), []string{"db"}) {
		t.Fatal(m)
	}
	if !gone(pid) || e.networks() != "[]" || e.f.get("other").Status != "running" {
		t.Error("left something", e.networks())
	}
	if _, err := os.Lstat(e.o.Dir); !os.IsNotExist(err) {
		t.Error("the folder stays", err)
	}
	for _, r := range e.f.requestsTo("DELETE", "/volumes/*") {
		if r.Path != "/volumes/"+vVolume {
			t.Error("a volume was touched:", r.Path)
		}
	}
}

// record writes a record for f without any gate.
func record(t *testing.T, f *fakeDocker) string {
	t.Helper()
	path := shortDir(t) + "/v.json"
	b := `{"v":1,"dir":"` + shortDir(t) + `/D","label":"v","upstream":"` + f.socket + `","program":"/x/docker-gate"}`
	if err := os.WriteFile(path, []byte(b), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestEndAnswersInTimeAndKeepsTheRecord(t *testing.T) {
	f := newFakeDocker(t)
	f.add(ofTask("db", 256))
	f.hold("DELETE", "/containers/*")
	f.hold("POST", "/containers/*/stop")
	r := record(t, f)
	begin := time.Now()
	got := line(End(r, 30*time.Second, 2*time.Second))
	if took := time.Since(begin); took > 2*time.Second {
		t.Error("took", took)
	}
	if got != `{"ok":true,"ended":[],"left":["db"]}` {
		t.Error(got)
	}
	if _, err := os.Stat(r); err != nil {
		t.Error("the record is gone", err)
	}
}

func TestEndNamesWhatStays(t *testing.T) {
	f := newFakeDocker(t)
	f.add(ofTask("stuck", 256))
	id := f.add(ofTask("db", 256))
	f.fail("DELETE", "/containers/"+f.get("stuck").ID, 500, "device busy")
	r := record(t, f)
	got := line(End(r, 0, 1500*time.Millisecond))
	if got != `{"ok":true,"ended":["db"],"left":["stuck"]}` || f.get(id).Status != "" {
		t.Error(got)
	}
	if _, err := os.Stat(r); err != nil {
		t.Error("the record is gone", err)
	}
}

func TestEndWithoutDockerKeepsTheRecord(t *testing.T) {
	f := newFakeDocker(t)
	r := record(t, f)
	f.down()
	got := line(End(r, 0, time.Second))
	if !strings.HasPrefix(got, `{"ok":false,"error":"no-docker"`) {
		t.Error(got)
	}
	if _, err := os.Stat(r); err != nil {
		t.Error("the record is gone", err)
	}
}

// An end asks a gate only in a folder that is private.
func TestEndAsksNobodyInAFolderThatIsNotPrivate(t *testing.T) {
	f := newFakeDocker(t)
	r := record(t, f)
	rec, err := readRecord(r)
	if err != nil {
		t.Fatal(err)
	}
	os.Mkdir(rec.Dir, 0o700)
	l, err := net.Listen("unix", filepath.Join(rec.Dir, controlSocket))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	os.Chmod(rec.Dir, 0o755)
	asked := make(chan struct{}, 1)
	go func() {
		if c, err := l.Accept(); err == nil {
			asked <- struct{}{}
			c.Close()
		}
	}()
	if got := line(End(r, 0, 2*time.Second)); !strings.HasPrefix(got, `{"ok":true`) {
		t.Error(got)
	}
	select {
	case <-asked:
		t.Error("asked")
	default:
	}
}

// moved is a gate that was started against one Docker, crashed, and is started
// against another.
func moved(t *testing.T) (e *env, before *fakeDocker) {
	t.Helper()
	e = newEnv(t)
	e.mustStart()
	kill(e.pid())
	before = e.f
	left := ofTask("db", 1024)
	left.Restart = "always"
	before.add(left)
	e.f = newFakeDocker(t)
	e.o.Upstream = e.f.socket
	return e, before
}

func kept(e *env) []string {
	m, _ := filepath.Glob(e.o.Record + ".old-*")
	return m
}

func TestStartEndsWhatIsOnTheEarlierSocket(t *testing.T) {
	e, before := moved(t)
	m := e.mustStart()
	if !slices.Equal(ended(m), []string{"db"}) || before.get("db").Status != "" {
		t.Error(m, before.get("db").Status)
	}
	if r, _ := readRecord(e.o.Record); r.Upstream != e.f.socket || len(kept(e)) != 0 {
		t.Error(r, kept(e))
	}
}

func TestAnEarlierSocketThatCannotBeReachedIsTriedAgain(t *testing.T) {
	for _, by := range []string{"start", "end"} {
		e, before := moved(t)
		before.down()
		dead := deadSocket(t, before.socket)
		e.mustStart()
		if r, _ := readRecord(e.o.Record); r.Upstream != e.f.socket {
			t.Fatal("the new record", r)
		}
		if len(kept(e)) != 1 {
			t.Fatal("kept", kept(e))
		}
		if r, _ := readRecord(kept(e)[0]); r.Upstream != before.socket {
			t.Error("kept", r)
		}
		if b, _ := os.ReadFile(filepath.Join(e.o.Dir, logFile)); !strings.Contains(string(b), before.socket) {
			t.Errorf("the log does not say it: %s", b)
		}
		if by == "end" {
			// while it can't be reached, the records stay
			m := e.run("end", "--record", e.o.Record, "--grace-s", "0", "--limit-s", "2")
			if m["ok"] != true || len(m["left"].([]any)) != 1 || len(kept(e)) != 1 {
				t.Error(m, kept(e))
			}
			if _, err := os.Stat(e.o.Record); err != nil {
				t.Error("the record is gone", err)
			}
		}
		dead()
		before.up()
		var m map[string]any
		if by == "start" {
			m = e.mustStart()
		} else {
			m = e.run("end", "--record", e.o.Record, "--grace-s", "0", "--limit-s", "10")
		}
		if !slices.Equal(ended(m), []string{"db"}) || before.get("db").Status != "" || len(kept(e)) != 0 {
			t.Error(by, m, kept(e))
		}
	}
}

func TestKeepEndsNothingOnTheEarlierSocketButRemembersIt(t *testing.T) {
	e, before := moved(t)
	e.o.Keep = true
	e.mustStart()
	if before.get("db").Status != "running" || len(kept(e)) != 1 {
		t.Error(before.get("db").Status, kept(e))
	}
}

// The earlier socket has end's whole time, however fast the current one is done,
// and also when the current one is away.
func TestEndGivesTheEarlierSocketItsTime(t *testing.T) {
	for _, away := range []bool{false, true} {
		f, before := newFakeDocker(t), newFakeDocker(t)
		r := record(t, f)
		old := gateRecord{V: 1, Dir: "/nowhere", Label: "v", Upstream: before.socket}
		if err := writeRecord(earlierPath(r, old), old); err != nil {
			t.Fatal(err)
		}
		before.add(ofTask("db", 256))
		if away {
			f.down()
		}
		release := before.hold("DELETE", "/containers/*")
		time.AfterFunc(900*time.Millisecond, release)
		got := line(End(r, 0, 4*time.Second))
		want := `{"ok":true,"ended":["db"],"left":[]}`
		if away {
			want = `{"ok":false,"error":"no-docker"`
		}
		if !strings.HasPrefix(got, want) || before.get("db").Status != "" {
			t.Error(away, got, before.get("db").Status)
		}
	}
}

// deadSocket leaves a socket at path that nobody answers; remove takes it away.
func deadSocket(t *testing.T, path string) (remove func()) {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	return func() { os.Remove(path) }
}

func TestEndDropsTheRecordOfAnEarlierSocketThatIsGone(t *testing.T) {
	for _, stays := range []bool{false, true} {
		f := newFakeDocker(t)
		r := record(t, f)
		rec, err := readRecord(r)
		if err != nil {
			t.Fatal(err)
		}
		os.Mkdir(rec.Dir, 0o700)
		gone := filepath.Join(shortDir(t), "no")
		old := gateRecord{V: 1, Dir: rec.Dir, Label: "v", Upstream: gone}
		if err := writeRecord(earlierPath(r, old), old); err != nil {
			t.Fatal(err)
		}
		want := `{"ok":true,"ended":[],"left":[]}`
		if stays { // something else keeps D, and with it the log
			f.add(ofTask("stuck", 256))
			f.fail("DELETE", "/containers/*", 500, "busy")
			want = `{"ok":true,"ended":[],"left":["stuck"]}`
		}
		if got := line(End(r, 0, time.Second)); got != want {
			t.Error(stays, got)
		}
		if left := earlierRecords(r); len(left) != 0 {
			t.Error(stays, "kept", left)
		}
		if stays {
			b, _ := os.ReadFile(filepath.Join(rec.Dir, logFile))
			if strings.Count(string(b), "\n") != 1 || !strings.Contains(string(b), gone) {
				t.Errorf("log: %q", b)
			}
		} else if _, err := os.Stat(r); !os.IsNotExist(err) {
			t.Error("the record stays", err)
		}
	}
}
