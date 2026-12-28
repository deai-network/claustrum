package main

import (
	"os"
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
	if len(e.f.requestsTo("DELETE", "/volumes/*")) != 0 {
		t.Error("volumes were touched")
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
