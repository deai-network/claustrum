package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

func (e *env) stop() map[string]any {
	e.t.Helper()
	return e.run("stop", "--record", e.o.Record)
}

func (e *env) listed() (names []string, m map[string]any) {
	e.t.Helper()
	m = e.run("list", "--record", e.o.Record)
	list, _ := m["containers"].([]any)
	for _, v := range list {
		names = append(names, v.(map[string]any)["name"].(string))
	}
	return names, m
}

func TestStopLeavesTheContainersAndRemovesTheBuilder(t *testing.T) {
	for _, only := range []bool{false, true} {
		e := newEnv(t)
		if only {
			e = countEnv(t)
		}
		e.mustStart()
		e.f.add(ofTask("db", 1024))
		e.f.add(ofTask("web", 512))
		e.f.add(ofTask(vContainer, 256))
		e.f.addVolume(vVolume)
		e.f.addVolume("data")
		nc := e.f.client()
		r, err := nc.Post("http://docker/networks/create", "application/json", bytes.NewReader([]byte(`{"Name":"net","Labels":{"optio.task":"v"}}`)))
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		pid := e.pid()
		folder, err := os.Stat(filepath.Join(e.o.Dir, agentDir))
		if err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(buildxDir(e.o.Dir), 0o700)

		m := e.stop()
		if m["ok"] != true || !slices.Equal(ended(m), []string{vContainer}) || len(m["left"].([]any)) != 0 {
			t.Fatal(only, m)
		}
		if !gone(pid) {
			t.Error("serve lives")
		}
		if e.f.get("db").Status != "running" || e.f.get("web").Status != "running" || e.f.get(vContainer).Status != "" ||
			e.f.volumeNames() != "data" || e.networks() == "[]" {
			t.Error(only, e.f.get("db").Status, e.f.volumeNames(), e.networks())
		}
		if !exists(e.o.Record) || exists(buildxDir(e.o.Dir)) {
			t.Error("record", exists(e.o.Record), "buildx", exists(buildxDir(e.o.Dir)))
		}
		// the folder that the agent and its containers know stays, and so does a
		// name under it: Docker makes a folder where a mounted path is missing
		if !exists(filepath.Join(e.o.Dir, agentSocket)) {
			t.Error("nothing lies at the socket's path")
		}

		// and a gate started again listens there
		e.mustStart()
		again, err := os.Stat(filepath.Join(e.o.Dir, agentDir))
		if err != nil || !os.SameFile(folder, again) {
			t.Error("another folder", err)
		}
		if got, err := unixGet(filepath.Join(e.o.Dir, agentSocket), "/_ping"); got != "OK" {
			t.Error(got, err)
		}
		e.stop()

		// end works after stop
		m = e.run("end", "--record", e.o.Record, "--grace-s", "0", "--limit-s", "10")
		if !slices.Equal(ended(m), []string{"db", "web"}) || len(m["left"].([]any)) != 0 {
			t.Error(m)
		}
		if exists(e.o.Record) || exists(e.o.Dir) {
			t.Error("record", exists(e.o.Record), "folder", exists(e.o.Dir))
		}
	}
}

func TestStopOfNothingAndWithoutDocker(t *testing.T) {
	e := newEnv(t)
	if m := e.stop(); m["ok"] != true || len(ended(m)) != 0 {
		t.Error(m)
	}
	e.mustStart()
	pid := e.pid()
	e.f.down()
	if m := e.stop(); m["ok"] != false || m["error"] != "no-docker" {
		t.Error(m)
	}
	if !gone(pid) || !exists(e.o.Record) {
		t.Error("serve or the record")
	}
}

func TestListNamesAllButTheBuilderWithNoGate(t *testing.T) {
	e := newEnv(t)
	if names, m := e.listed(); m["ok"] != true || m["containers"] == nil || names != nil {
		t.Error("without a record:", m)
	}
	e.mustStart()
	kill(e.pid())
	started := time.Date(2026, 12, 29, 1, 2, 3, 0, time.UTC)
	db := ofTask("db", 1024)
	db.Image, db.StartedAt, db.Used, db.Cache = "postgres:17", started, 300<<20+1, 100<<20
	id := e.f.add(db)
	stopped := e.f.add(fakeContainer{Name: "made", Status: "created", Image: "x", Labels: map[string]string{"optio.task": "v"}})
	e.f.add(ofTask(vContainer, 256))
	e.f.add(fakeContainer{Name: "other", Status: "running"})
	var out bytes.Buffer
	if code := run([]string{"list", "--record", e.o.Record}, &out); code != 0 {
		t.Fatal(code, out.String())
	}
	var got, want any
	json.Unmarshal(out.Bytes(), &got)
	json.Unmarshal([]byte(`{"ok":true,"containers":[`+
		`{"id":"`+id+`","name":"db","image":"postgres:17","state":"running","startedAt":"2026-12-29T01:02:03Z","memoryMb":201,"limitMb":1024},`+
		`{"id":"`+stopped+`","name":"made","image":"x","state":"created","startedAt":null,"memoryMb":null,"limitMb":null}]}`), &want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s", out.String())
	}
	// a container whose use can't be told is listed all the same
	e.f.fail("GET", "/containers/*/stats", 500, "no")
	if names, m := e.listed(); !slices.Equal(names, []string{"db", "made"}) {
		t.Error(m)
	}
}

func TestListExits3WhenDockerCantBeAsked(t *testing.T) {
	e := newEnv(t)
	e.mustStart()
	e.f.down()
	var out bytes.Buffer
	if code := run([]string{"list", "--record", e.o.Record}, &out); code != 3 {
		t.Error(code, out.String())
	}
	if m := oneLine(t, &out); m["ok"] != false || m["error"] != "no-docker" {
		t.Error(m)
	}
}

// What lies on an earlier run's Docker is the task's too.
func TestListAndStopSeeTheEarlierSocket(t *testing.T) {
	e, before := moved(t)
	before.add(ofTask(vContainer, 256))
	e.o.Keep = true
	e.mustStart()
	e.f.add(ofTask("web", 512))
	if names, m := e.listed(); !slices.Equal(names, []string{"db", "web"}) {
		t.Error(m)
	}
	if m := e.stop(); m["ok"] != true || !slices.Equal(ended(m), []string{vContainer}) {
		t.Error(m)
	}
	if before.get("db").Status != "running" || before.get(vContainer).Status != "" || len(kept(e)) != 1 {
		t.Error(before.get("db").Status, kept(e))
	}
	// an earlier Docker that does not answer: nothing is counted as gone
	before.down()
	dead := deadSocket(t, before.socket)
	defer dead()
	var out bytes.Buffer
	if code := run([]string{"list", "--record", e.o.Record}, &out); code != 3 {
		t.Error(code, out.String())
	}
}
