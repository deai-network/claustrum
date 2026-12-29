package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// countOnly is a proxy gate without a budget: no ledger.
func countOnly(t *testing.T) *testGate {
	t.Helper()
	h := newTestGate(t)
	h.g.Ledger, h.g.Builds = nil, ""
	return h
}

func TestCountOnlyCreateKeepsTheClientsMemoryAndAddsTheLabel(t *testing.T) {
	for _, v := range prefixes {
		h := countOnly(t)
		for name, body := range map[string]string{
			"none":  `{"Image":"x"}`,
			"named": `{"Image":"x","HostConfig":{"Memory":99999999999,"MemorySwap":-1,"MemoryReservation":5}}`,
		} {
			if a := h.do("POST", v+"/containers/create?name="+name, body); a.status != 201 {
				t.Fatalf("%s: %d %s", name, a.status, a.body)
			}
		}
		for name, want := range map[string][3]int64{"none": {}, "named": {99999999999, -1, 5}} {
			c := h.f.get(name)
			if got := [3]int64{c.Memory, c.MemorySwap, c.Reservation}; got != want || c.Labels["optio.task"] != testLabel {
				t.Errorf("%s: %v %v", name, got, c.Labels)
			}
		}
	}
}

func TestCountOnlyCreateStillPutsTheGatesSocketForDockers(t *testing.T) {
	h := countOnly(t)
	h.do("POST", "/containers/create?name=c", `{"Image":"x","HostConfig":{"Binds":["`+h.f.socket+`:/var/run/docker.sock"]}}`)
	if b := h.f.get("c").Binds; len(b) != 1 || b[0] != h.socket+":/var/run/docker.sock" {
		t.Error(b)
	}
}

func TestCountOnlyLabelsComposeNetworksAndVolumes(t *testing.T) {
	h := countOnly(t)
	for _, kind := range []string{"networks", "volumes"} {
		if a := h.do("POST", "/v1.45/"+kind+"/create", `{"Name":"p_default"}`); a.status != 201 {
			t.Fatal(a)
		}
		labels, _ := h.sent("POST", "/"+kind+"/create")["Labels"].(map[string]any)
		if labels["optio.task"] != testLabel {
			t.Error(kind, labels)
		}
	}
}

func TestCountOnlyStartsAndUpdatesAnything(t *testing.T) {
	h := countOnly(t)
	mine := h.container(true, fakeContainer{Name: "mine", Status: "created"})
	other := h.container(false, fakeContainer{Name: "other", Status: "created"})
	for _, id := range []string{mine, other} {
		if a := h.do("POST", "/v1.45/containers/"+id+"/start", ""); a.status != 204 {
			t.Error(a)
		}
		if a := h.do("POST", "/containers/"+id+"/update", `{"Memory":99999999999}`); a.status != 200 {
			t.Error(a)
		}
	}
}

func TestCountOnlyBuildsPassWithoutANotice(t *testing.T) {
	h := countOnly(t)
	for _, p := range []string{"/build", "/session", "/grpc"} {
		if a := h.do("POST", "/v1.45"+p, ""); a.status != 200 {
			t.Errorf("%s: %d %s", p, a.status, a.body)
		}
	}
	if n := h.g.Notes.Since(0); len(n) != 0 {
		t.Error(n)
	}
}

func TestCountOnlyRefusesSwarmAndPluginsWithoutSpeakingOfMemory(t *testing.T) {
	h := countOnly(t)
	for p, part := range map[string]string{"/services/create": "swarm", "/swarm/init": "swarm", "/plugins/pull": "plugin"} {
		a := h.do("POST", "/v1.45"+p, `{}`)
		h.refused(a, part)
		if strings.Contains(a.body, "memory") {
			t.Error(a.body)
		}
	}
	if got := h.changes(); got != nil {
		t.Errorf("passed on: %v", got)
	}
}

func countEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.o = StartOptions{Record: e.o.Record, Dir: e.o.Dir, Label: e.o.Label, Upstream: e.o.Upstream, CountOnly: true}
	return e
}

func TestStartCountOnly(t *testing.T) {
	e := countEnv(t)
	e.f.add(ofTask("db", 1024))
	free := ofTask("web", 0)
	e.f.add(free)
	e.f.add(fakeContainer{Name: "stopped", Status: "exited", Labels: map[string]string{"optio.task": "v"}})
	e.f.add(fakeContainer{Name: "other", Status: "running"})
	m := e.mustStart()
	if len(ended(m)) != 0 || m["builder"] != nil || m["buildxConfig"] != nil || m["socket"] != filepath.Join(e.o.Dir, agentSocket) {
		t.Error(m)
	}
	var out bytes.Buffer
	run([]string{"status", "--dir", e.o.Dir}, &out)
	want := `{"ok":true,"budgetMb":null,"agentMb":null,"containers":[{"name":"db","mb":1024,"state":"running"},` +
		`{"name":"web","mb":0,"state":"running"}],"notices":[]}` + "\n"
	if out.String() != want {
		t.Errorf("status %s", out.String())
	}
	if m := e.run("set-budget", "--dir", e.o.Dir, "--budget-mb", "512"); m["error"] != "no-budget" {
		t.Error(m)
	}
	if e.limit() != "" || e.f.get("web").Status != "running" {
		t.Error("limit", e.limit(), e.f.get("web").Status)
	}
	// an out of memory of a container with a limit of its own is still told
	eventually(t, "the oom notice", func() bool {
		e.f.oom("db")
		m := e.run("status", "--dir", e.o.Dir)
		return len(m["notices"].([]any)) > 0
	})
}

func TestCountOnlyRunThroughTheWholeGate(t *testing.T) {
	e := countEnv(t)
	e.mustStart()
	socket := filepath.Join(e.o.Dir, agentSocket)
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true,
		Dial: func(_, _ string) (net.Conn, error) { return net.Dial("unix", socket) }}}
	for path, want := range map[string]int{"/containers/create?name=db": 201, "/build": 200} {
		r, err := c.Post("http://docker"+path, "application/json", strings.NewReader(`{"Image":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != want {
			t.Error(path, r.StatusCode, string(b))
		}
	}
	if b, _ := os.ReadFile(filepath.Join(e.o.Dir, logFile)); strings.Contains(string(b), "panic") {
		t.Error(string(b))
	}
}

func TestStartCountOnlyWithoutDocker(t *testing.T) {
	e := countEnv(t)
	e.f.down()
	if m := e.start(); m["error"] != "no-docker" {
		t.Fatal(m)
	}
}
