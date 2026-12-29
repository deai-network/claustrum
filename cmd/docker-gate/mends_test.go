package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// theBuilder is the image builder as a gate with a budget lets buildx make it.
func theBuilder(mb int) fakeContainer {
	c := ofTask(vContainer, mb)
	c.Labels["optio.builder"] = "v"
	return c
}

// The use is read once: what passes is taken over, whatever it says next.
func TestStartReadsTheUseOnceAndStopsNothing(t *testing.T) {
	for name, later := range map[string]string{"fails": "exit 1", "grows": "echo 3145728000 0"} {
		e := newEnv(t)
		mark := e.limits + ".n"
		e.o.UsageCmd = `if [ -e ` + mark + ` ]; then ` + later + `; else touch ` + mark + `; echo 0 0; fi`
		e.f.add(ofTask("db", 1024))
		e.f.add(ofTask("big", 1024))
		m := e.start()
		time.Sleep(300 * time.Millisecond)
		if m["ok"] != true || !slices.Equal(both(e), []string{"running", "running"}) ||
			len(e.f.requestsTo("POST", "/containers/*/stop")) != 0 || e.limit() != "2048" {
			t.Error(name, m, both(e), "limit", e.limit())
		}
	}
}

func TestAContainerIsListedOnceAfterThereAndBack(t *testing.T) {
	e, before := moved(t)
	e.mustStart()
	e.f.add(ofTask("web", 512))
	b := e.f
	e.f, e.o.Upstream = before, before.socket
	e.mustStart()
	if names, m := e.listed(); !slices.Equal(names, []string{"db", "web"}) {
		t.Error(m)
	}
	if k := kept(e); len(k) != 1 {
		t.Error("kept", k)
	} else if r, _ := readRecord(k[0]); r.Upstream != b.socket {
		t.Error("kept", r)
	}
}

// Two ways to the same Docker are one.
func TestOneDockerUnderTwoNamesListsAContainerOnce(t *testing.T) {
	e := newEnv(t)
	e.mustStart()
	other := filepath.Join(shortDir(t), "s")
	if err := os.Symlink(e.f.socket, other); err != nil {
		t.Fatal(err)
	}
	old := gateRecord{V: 1, Dir: e.o.Dir, Label: "v", Upstream: other}
	if err := writeRecord(earlierPath(e.o.Record, old), old); err != nil {
		t.Fatal(err)
	}
	e.f.add(ofTask("db", 256))
	if names, m := e.listed(); !slices.Equal(names, []string{"db"}) {
		t.Error(m)
	}
}

func TestAnEarlierRecordWithNothingLeftIsDropped(t *testing.T) {
	for _, by := range []string{"start", "stop"} {
		for _, what := range []string{"nothing", "a stopped container", "a network"} {
			e, before := moved(t)
			before.stop("db")
			if what != "a stopped container" {
				before.mu.Lock()
				before.forget(before.find("db"))
				before.mu.Unlock()
			}
			if what == "a network" {
				r, err := before.client().Post("http://docker/networks/create", "application/json",
					strings.NewReader(`{"Name":"net","Labels":{"optio.task":"v"}}`))
				if err != nil {
					t.Fatal(err)
				}
				r.Body.Close()
			}
			if by == "stop" {
				e.o.Keep = true
			}
			e.mustStart()
			if by == "stop" {
				if m := e.stop(); m["ok"] != true {
					t.Fatal(m)
				}
			}
			want := 1
			if what == "nothing" {
				want = 0
			}
			if len(kept(e)) != want {
				t.Error(by, what, "kept", kept(e))
			}
		}
	}
}

func post(t *testing.T, e *env, path, body string) int {
	t.Helper()
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: dialUnix(filepath.Join(e.o.Dir, agentSocket))}}
	r, err := c.Post("http://docker"+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	io.Copy(io.Discard, r.Body)
	return r.StatusCode
}

// Only the builder itself is left out of a list and removed by "stop": a
// counting gate makes none, whatever a container is called.
func TestAContainerNamedLikeTheBuilderIsTheAgents(t *testing.T) {
	e := countEnv(t)
	e.mustStart()
	if code := post(t, e, "/containers/create?name="+vContainer, `{"Image":"x","Labels":{"optio.builder":"v"}}`); code != 201 {
		t.Fatal(code)
	}
	post(t, e, "/containers/"+vContainer+"/start", "")
	if names, m := e.listed(); !slices.Equal(names, []string{vContainer}) {
		t.Error(m)
	}
	if m := e.stop(); len(ended(m)) != 0 || e.f.get(vContainer).Status != "running" {
		t.Error(m, e.f.get(vContainer).Status)
	}
	if m := e.mustStart(); len(ended(m)) != 0 || e.f.get(vContainer).Status != "running" {
		t.Error(m)
	}
}

func TestTheBuilderMadeThroughABudgetGateIsKnownAsSuch(t *testing.T) {
	e := newEnv(t)
	e.mustStart()
	if code := post(t, e, "/containers/create?name="+vContainer, `{"Image":"x"}`); code != 201 {
		t.Fatal(code)
	}
	if names, m := e.listed(); names != nil {
		t.Error(m)
	}
	if m := e.stop(); !slices.Equal(ended(m), []string{vContainer}) {
		t.Error(m)
	}
}

// A builder made by an earlier version has no label: its cache volume tells it.
func TestABuilderWithoutTheLabelIsKnownByItsVolume(t *testing.T) {
	e := newEnv(t)
	old := ofTask(vContainer, 256)
	old.Mounts = []map[string]any{{"Type": "volume", "Source": vVolume, "Target": "/var/lib/buildkit"}}
	e.f.add(old)
	if m := e.mustStart(); !slices.Equal(ended(m), []string{vContainer}) {
		t.Error(m)
	}
}

func serves(dir string) (pids []int) {
	all, _ := filepath.Glob("/proc/[0-9]*")
	for _, p := range all {
		var pid int
		for _, ch := range filepath.Base(p) {
			pid = pid*10 + int(ch-'0')
		}
		if w := cmdline(pid); len(w) > 1 && w[1] == "serve" && slices.Contains(w, dir) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func TestTwoStartsAtOnceLeaveOneServe(t *testing.T) {
	e := newEnv(t)
	t.Cleanup(func() {
		for _, pid := range serves(e.o.Dir) {
			kill(pid)
		}
	})
	program(t)
	for range 5 {
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if m := e.start(); m["ok"] != true {
					t.Error(m)
				}
			}()
		}
		wg.Wait()
		if s := serves(e.o.Dir); len(s) != 1 || s[0] != e.pid() {
			t.Fatal("serves", s, "noted", e.pid())
		}
	}
	// end waits for no lock that nobody holds, and leaves no file of its own
	e.run("end", "--record", e.o.Record, "--grace-s", "0", "--limit-s", "10")
	if l, _ := os.ReadDir(filepath.Dir(e.o.Record)); len(l) != 0 {
		t.Error("left beside the record:", l)
	}
}

func remount(m map[string]any) (out []string) {
	l, ok := m["remount"].([]any)
	if !ok {
		return []string{"no list"}
	}
	for _, v := range l {
		out = append(out, v.(string))
	}
	return out
}

func TestStartNamesTheContainersThatHoldTheOldSocket(t *testing.T) {
	for _, e := range []*env{newEnv(t), countEnv(t)} {
		if m := e.mustStart(); remount(m) != nil {
			t.Error(m)
		}
		socket := filepath.Join(e.o.Dir, agentSocket)
		add := func(name, status string, binds []string, mounts []map[string]any) {
			c := ofTask(name, 256)
			c.Status, c.Binds, c.Mounts = status, binds, mounts
			e.f.add(c)
		}
		add("bound", "running", []string{socket + ":/var/run/docker.sock"}, nil)
		add("mounted", "paused", nil, []map[string]any{{"Type": "bind", "Source": socket, "Target": "/s"}})
		add("stopped", "exited", []string{socket + ":/s"}, nil)
		add("folder", "running", []string{filepath.Dir(socket) + ":/d"}, nil)
		add("plain", "running", nil, nil)
		e.f.add(fakeContainer{Name: "other", Status: "running", Binds: []string{socket + ":/s"}})
		e.stop()
		if m := e.mustStart(); !slices.Equal(remount(m), []string{"bound", "mounted"}) {
			t.Error(m)
		}
	}
}
