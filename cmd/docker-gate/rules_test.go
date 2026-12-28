package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const oneMB = 1 << 20

// sent is the body of the one request of that kind that reached Docker.
func (h *testGate) sent(method, pattern string) map[string]any {
	h.t.Helper()
	rs := h.f.requestsTo(method, pattern)
	if len(rs) != 1 {
		h.t.Fatalf("%s %s reached Docker %d times", method, pattern, len(rs))
	}
	var m map[string]any
	if err := json.Unmarshal(rs[0].Body, &m); err != nil {
		h.t.Fatalf("%s: %v", rs[0].Body, err)
	}
	return m
}

func TestCreateGetsALimitAndTheLabel(t *testing.T) {
	for _, v := range prefixes {
		h := newTestGate(t)
		a := h.do("POST", v+"/containers/create?name=db", `{"Image":"i","Labels":{"a":"b","optio.task":"other"},"HostConfig":{"Memory":0}}`)
		if a.status != 201 {
			t.Fatalf("%d %s", a.status, a.body)
		}
		c := h.f.get("db")
		if c.Memory != 1024*oneMB || c.MemorySwap != 1024*oneMB {
			t.Errorf("limit %d %d", c.Memory, c.MemorySwap)
		}
		if !reflect.DeepEqual(c.Labels, map[string]string{"a": "b", "optio.task": testLabel}) {
			t.Errorf("labels %v", c.Labels)
		}
		if h.lim.agentMB() != 4096 {
			t.Errorf("a create holds nothing: %d", h.lim.agentMB())
		}
		if r := h.f.requestsTo("POST", "/containers/create"); r[0].Versioned != (v != "") || r[0].Query.Get("name") != "db" {
			t.Errorf("path or query changed: %+v", r[0])
		}
	}
}

func TestCreateWithoutHostConfigOrLabels(t *testing.T) {
	for _, body := range []string{`{"Image":"i"}`, `{"Image":"i","HostConfig":null,"Labels":null}`} {
		h := newTestGate(t)
		if a := h.do("POST", "/containers/create?name=x", body); a.status != 201 {
			t.Fatalf("%d %s", a.status, a.body)
		}
		if c := h.f.get("x"); c.Memory != 1024*oneMB || c.MemorySwap != c.Memory || c.Labels["optio.task"] != testLabel {
			t.Errorf("%s: %+v", body, c)
		}
	}
}

func TestCreateKeepsANamedLimitAndCountsAReservation(t *testing.T) {
	for body, want := range map[string]int64{
		`{"HostConfig":{"Memory":67108865,"MemorySwap":-1}}`: 67108865,
		`{"HostConfig":{"MemoryReservation":1572864000}}`:    1500 * oneMB,
	} {
		h := newTestGate(t)
		h.do("POST", "/containers/create?name=x", body)
		if c := h.f.get("x"); c.Memory != want || c.MemorySwap != want {
			t.Errorf("%s: %d %d", body, c.Memory, c.MemorySwap)
		}
	}
}

func TestCreateThatNeverFitsIsRefused(t *testing.T) {
	for _, v := range prefixes {
		h := newTestGate(t)
		h.refused(h.do("POST", v+"/containers/create", `{"HostConfig":{"Memory":4294967296}}`), "can go to containers")
		h.refused(h.do("POST", v+"/containers/create", `{"HostConfig":{"Memory":9223372036854775807}}`), "can go to containers")
		if got := h.changes(); got != nil {
			t.Errorf("passed on: %v", got)
		}
	}
}

func TestAnUnknownFieldInABodySurvives(t *testing.T) {
	h := newTestGate(t)
	h.do("POST", "/containers/create", `{"Zzz":{"big":12345678901234567890,"s":"<&>"},"HostConfig":{"Later":[1,null]}}`)
	raw := string(h.f.requestsTo("POST", "/containers/create")[0].Body)
	for _, part := range []string{`"Zzz":{"big":12345678901234567890,"s":"<&>"}`, `"Later":[1,null]`} {
		if !strings.Contains(raw, part) {
			t.Errorf("%s lost in %s", part, raw)
		}
	}
}

func TestFieldNamesAreReadAsDockerReadsThem(t *testing.T) {
	h := newTestGate(t)
	h.do("POST", "/containers/create?name=x", `{"hostconfig":{"memory":536870912,"MEMORYSWAP":-1},"labels":{"a":"b"}}`)
	if c := h.f.get("x"); c.Memory != 512*oneMB || c.MemorySwap != 512*oneMB || c.Labels["a"] != "b" || c.Labels["optio.task"] != testLabel {
		t.Errorf("%+v", c)
	}
	sent := h.sent("POST", "/containers/create")
	if len(sent) != 2 || sent["HostConfig"] == nil || sent["Labels"] == nil {
		t.Errorf("not under Docker's own names: %v", sent)
	}
	h.refused(h.do("POST", "/containers/create", `{"HostConfig":{"memory":8589934592}}`), "can go to containers")
}

// Old Docker reads host settings at the top of the body too.
func TestMemoryAtTheTopOfACreateIsJudged(t *testing.T) {
	h := newTestGate(t)
	h.do("POST", "/containers/create?name=x", `{"Memory":536870912,"memoryswap":-1,"HostConfig":{}}`)
	if c := h.f.get("x"); c.Memory != 512*oneMB || c.MemorySwap != 512*oneMB {
		t.Errorf("%+v", c)
	}
	if sent := h.sent("POST", "/containers/create"); len(sent) != 2 {
		t.Errorf("top fields left: %v", sent)
	}
	h.refused(h.do("POST", "/containers/create", `{"Memory":8589934592}`), "can go to containers")
}

func TestABodyThatCannotBeReadIsRefused(t *testing.T) {
	h := newTestGate(t)
	id := h.container(true, fakeContainer{Name: "c", Memory: 64 * oneMB})
	big := `{"Image":"` + strings.Repeat("a", 16*oneMB) + `"}`
	bodies := []string{``, `{`, `[]`, `null`, `"x"`, `{} {}`, `{}x`,
		`{"HostConfig":{},"hostconfig":{"Memory":8589934592}}`,
		`{"HostConfig":{},"HostConfig":{}}`,
		`{"HostConfig":{"Memory":1,"memory":8589934592}}`,
		"{\"HostConfig\":{\"MemorySwap\":1,\"Memory\u017fwap\":2}}",
		`{"Labels":{},"LABELS":{}}`,
		`{"HostConfig":{"Memory":"1g"}}`,
		`{"HostConfig":{"Memory":1.5}}`,
		`{"HostConfig":{"Memory":-1}}`,
		`{"HostConfig":[]}`,
		`{"HostConfig":{"Binds":"x"}}`,
		`{"HostConfig":{"Mounts":[{"Source":"/a","source":"/b"}]}}`,
		big,
	}
	for _, path := range []string{"/containers/create", "/containers/" + id + "/update"} {
		for _, body := range bodies {
			if strings.Contains(path, "update") && (strings.Contains(body, "HostConfig") || strings.Contains(body, "LABELS")) {
				continue
			}
			a := h.do("POST", path, body)
			if a.status != 403 || !strings.Contains(a.body, "optio: ") {
				t.Errorf("%s %.60s: %d %.200s", path, body, a.status, a.body)
			}
		}
	}
	h.refused(h.do("POST", "/containers/"+id+"/update", `{"Memory":1,"memory":8589934592}`), "")
	h.refused(h.do("POST", "/networks/create", `{"Labels":{},"labels":{}}`), "")
	h.refused(h.do("POST", "/volumes/create", `{`), "")
	if got := h.changes(); got != nil {
		t.Errorf("passed on: %v", got)
	}
}

func TestAChunkedBodyIsJudged(t *testing.T) {
	h := newTestGate(t)
	chunked := func(body string) string {
		return "POST /containers/create?name=x HTTP/1.1\r\nHost: d\r\nConnection: close\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n" +
			strconv.FormatInt(int64(len(body)), 16) + "\r\n" + body + "\r\n0\r\n\r\n"
	}
	h.refused(h.raw("POST", chunked(`{"HostConfig":{"Memory":8589934592}}`)), "can go to containers")
	if a := h.raw("POST", chunked(`{}`)); a.status != 201 || h.f.get("x").Memory != 1024*oneMB {
		t.Errorf("%d %s", a.status, a.body)
	}
}

func TestAPathNotInItsPlainFormIsRefused(t *testing.T) {
	h := newTestGate(t)
	for _, p := range []string{"/containers/%2e./create", "/containers/x/../create", "/containers//create",
		"/containers/create/", "/v1.45//containers/create", "/%2e%2e/containers/create", "/./containers/create",
		"/containers/x%2f..%2fcreate"} {
		h.refused(h.do("POST", p, `{}`), "path")
	}
	if got := h.changes(); got != nil {
		t.Errorf("passed on: %v", got)
	}
}

// An encoding that only spells the plain path is judged, and Docker gets what
// was judged.
func TestAnEncodedPathIsJudged(t *testing.T) {
	h := newTestGate(t)
	h.refused(h.do("POST", "/containers/%63reate", `{"HostConfig":{"Memory":8589934592}}`), "can go to containers")
	h.refused(h.do("POST", "/v1.45/containers%2Fcreate", `{"HostConfig":{"Memory":8589934592}}`), "can go to containers")
	h.refused(h.do("POST", "/v1/containers/create", `{"HostConfig":{"Memory":8589934592}}`), "can go to containers")
}

func TestTheRealSocketInAContainerBecomesTheGatesOwn(t *testing.T) {
	for _, v := range prefixes {
		h := newTestGate(t)
		link := filepath.Join(shortDir(t), "l")
		if err := os.Symlink(h.f.socket, link); err != nil {
			t.Fatal(err)
		}
		q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
		body := `{"HostConfig":{"binds":[` + q(h.f.socket+":/var/run/docker.sock") + `,` + q(link+":/s:ro") + `,"/etc:/e","vol:/v"],` +
			`"Mounts":[{"Type":"bind","source":` + q(link) + `,"Target":"/t","Extra":1},{"Type":"volume","Source":"vol","Target":"/u"}]}}`
		if a := h.do("POST", v+"/containers/create?name=x", body); a.status != 201 {
			t.Fatalf("%d %s", a.status, a.body)
		}
		c := h.f.get("x")
		want := []string{h.socket + ":/var/run/docker.sock", h.socket + ":/s:ro", "/etc:/e", "vol:/v"}
		if !slices.Equal(c.Binds, want) {
			t.Errorf("binds %v", c.Binds)
		}
		if c.Mounts[0]["Source"] != h.socket || c.Mounts[0]["Extra"] != 1.0 || c.Mounts[0]["source"] != nil || c.Mounts[1]["Source"] != "vol" {
			t.Errorf("mounts %v", c.Mounts)
		}
	}
}

func TestStartTakesAShare(t *testing.T) {
	for _, v := range prefixes {
		for _, verb := range []string{"start", "restart"} {
			h := newTestGate(t)
			id := h.container(true, fakeContainer{Name: "db", Memory: 512 * oneMB})
			a := h.do("POST", v+"/containers/db/"+verb, "")
			if a.status != 204 {
				t.Fatalf("%d %s", a.status, a.body)
			}
			if h.lim.agentMB() != 3584 || h.share(id) != 512 || !slices.Equal(h.looks(), []string{id}) {
				t.Errorf("%s: agent %d held %d looks %v", verb, h.lim.agentMB(), h.share(id), h.looks())
			}
			// Docker is asked by the full id: a name can change hands meanwhile
			if len(h.f.requestsTo("POST", "/containers/"+id+"/"+verb)) != 1 {
				t.Errorf("%v", h.changes())
			}
		}
	}
}

func TestTheShareIsTakenBeforeDockerIsAsked(t *testing.T) {
	h := newTestGate(t)
	h.container(true, fakeContainer{Name: "db", Memory: 512 * oneMB})
	seen := -1
	h.f.Handle("POST", "/containers/*/start", func(w http.ResponseWriter, r *http.Request) {
		seen = h.lim.agentMB()
		w.WriteHeader(204)
	})
	h.do("POST", "/containers/db/start", "")
	if seen != 3584 {
		t.Errorf("the agent had %d when Docker was asked", seen)
	}
}

func TestAStartThatDoesNotFitIsRefused(t *testing.T) {
	for _, v := range prefixes {
		h := newTestGate(t)
		h.container(true, fakeContainer{Name: "db", Memory: 4000 * oneMB, AutoRemove: false})
		h.refused(h.do("POST", v+"/containers/db/start", ""), "are free")
		if got := h.changes(); got != nil || h.lim.agentMB() != 4096 {
			t.Errorf("%v %d", got, h.lim.agentMB())
		}
	}
}

func TestARefusedRunWithRmIsDeleted(t *testing.T) {
	h := newTestGate(t)
	id := h.container(true, fakeContainer{Name: "db", Memory: 4000 * oneMB, AutoRemove: true})
	h.refused(h.do("POST", "/containers/db/start", ""), "are free")
	if h.f.get(id).Status != "" || !slices.Equal(h.changes(), []string{"DELETE /containers/" + id}) {
		t.Errorf("%v", h.changes())
	}
	// one that ran before stays, as does a refused restart
	h = newTestGate(t)
	ran := h.container(true, fakeContainer{Name: "old", Memory: 4000 * oneMB, AutoRemove: true, Status: "exited"})
	h.refused(h.do("POST", "/containers/old/start", ""), "are free")
	if h.f.get(ran).Status != "exited" {
		t.Error("deleted a container that had run")
	}
}

func TestAContainerWithoutALimitIsNotStarted(t *testing.T) {
	h := newTestGate(t)
	h.container(true, fakeContainer{Name: "db"})
	h.refused(h.do("POST", "/containers/db/start", ""), "no memory limit")
}

func TestAStartThatDockerRefusesFreesItsShare(t *testing.T) {
	h := newTestGate(t)
	id := h.container(true, fakeContainer{Name: "db", Memory: 512 * oneMB})
	h.f.fail("POST", "/containers/*/start", 500, "boom")
	a := h.do("POST", "/containers/db/start", "")
	if a.status != 500 || !strings.Contains(a.body, "boom") {
		t.Errorf("%d %s", a.status, a.body)
	}
	if h.lim.agentMB() != 4096 || h.share(id) != 0 || len(h.looks()) != 1 {
		t.Errorf("agent %d held %d", h.lim.agentMB(), h.share(id))
	}
}

func TestRestartKeepsTheShare(t *testing.T) {
	h := newTestGate(t)
	id := h.container(true, fakeContainer{Name: "db", Memory: 512 * oneMB})
	h.do("POST", "/containers/db/start", "")
	if a := h.do("POST", "/containers/db/restart?t=1", ""); a.status != 204 {
		t.Fatalf("%d %s", a.status, a.body)
	}
	if h.share(id) != 512 || h.lim.agentMB() != 3584 || slices.Contains(h.lim.calls(), 4096) {
		t.Errorf("%v", h.lim.calls())
	}
}

func TestOtherTasksContainersAreNotStarted(t *testing.T) {
	for _, v := range prefixes {
		h := newTestGate(t)
		h.container(false, fakeContainer{Name: "other", Status: "exited"})
		h.container(false, fakeContainer{Name: "asleep", Status: "paused"})
		run := h.container(false, fakeContainer{Name: "runs", Status: "running"})
		h.refused(h.do("POST", v+"/containers/other/start", ""), "this task")
		h.refused(h.do("POST", v+"/containers/other/restart", ""), "this task")
		h.refused(h.do("POST", v+"/containers/runs/start", ""), "this task")
		h.refused(h.do("POST", v+"/containers/asleep/unpause", ""), "this task")
		if got := h.changes(); got != nil {
			t.Errorf("passed on: %v", got)
		}
		if a := h.do("POST", v+"/containers/runs/restart", ""); a.status != 204 || len(h.f.requestsTo("POST", "/containers/"+run+"/restart")) != 1 {
			t.Errorf("%d %s", a.status, a.body)
		}
		if h.lim.agentMB() != 4096 {
			t.Error("another's container took a share")
		}
	}
}

func TestUnpauseTakesAShare(t *testing.T) {
	for _, v := range prefixes {
		h := newTestGate(t)
		id := h.container(true, fakeContainer{Name: "db", Status: "paused", Memory: 512 * oneMB})
		if a := h.do("POST", v+"/containers/db/unpause", ""); a.status != 204 || h.share(id) != 512 {
			t.Errorf("%d %s %d", a.status, a.body, h.share(id))
		}
	}
}

func TestAStartOfNothingIsDockersAnswer(t *testing.T) {
	h := newTestGate(t)
	for _, p := range []string{"/containers/none/start", "/containers/none/update"} {
		a := h.do("POST", p, `{}`)
		if a.status != 404 || !strings.Contains(a.body, "No such container: none") {
			t.Errorf("%d %s", a.status, a.body)
		}
	}
	if got := h.changes(); got != nil {
		t.Errorf("passed on: %v", got)
	}
}

// Docker before API 1.24 takes a new HostConfig from the body of a start.
func TestAStartDoesNotCarryABodyToDocker(t *testing.T) {
	h := newTestGate(t)
	h.container(true, fakeContainer{Name: "db", Memory: 512 * oneMB})
	h.refused(h.do("POST", "/v1.23/containers/db/start", `{"Memory":8589934592}`), "body")
	if a := h.do("POST", "/containers/db/start", `{}`); a.status != 204 {
		t.Fatalf("%d %s", a.status, a.body)
	}
	if r := h.f.requestsTo("POST", "/containers/*/start"); len(r) != 1 || r[0].Len != 0 {
		t.Errorf("%+v", r)
	}
}

func TestUpdateOfARunningContainerClaimsTheNewSize(t *testing.T) {
	for _, v := range prefixes {
		h := newTestGate(t)
		id := h.container(true, fakeContainer{Name: "db", Memory: 512 * oneMB, MemorySwap: 512 * oneMB})
		h.do("POST", "/containers/db/start", "")
		a := h.do("POST", v+"/containers/db/update", `{"memory":1073741824,"CpuShares":2}`)
		if a.status != 200 {
			t.Fatalf("%d %s", a.status, a.body)
		}
		if c := h.f.get(id); c.Memory != 1024*oneMB || c.MemorySwap != 1024*oneMB || h.share(id) != 1024 || h.lim.agentMB() != 3072 {
			t.Errorf("%+v %d", c, h.lim.agentMB())
		}
		h.refused(h.do("POST", v+"/containers/db/update", `{"Memory":4294967296}`), "are free")
		if h.share(id) != 1024 {
			t.Error("a refused update changed the share")
		}
		h.do("POST", v+"/containers/db/update", `{"Memory":268435456}`)
		if h.lim.agentMB() != 3840 {
			t.Errorf("shrunk: %d", h.lim.agentMB())
		}
	}
}

func TestUpdateOfAStoppedContainerOnlyHasToFitAtAll(t *testing.T) {
	h := newTestGate(t)
	id := h.container(true, fakeContainer{Name: "db", Memory: 512 * oneMB})
	h.lim.change(func(l *fakeLimiter) { l.use = 4000 })
	if a := h.do("POST", "/containers/db/update", `{"Memory":1073741824}`); a.status != 200 {
		t.Fatalf("%d %s", a.status, a.body)
	}
	if c := h.f.get(id); c.Memory != 1024*oneMB || c.MemorySwap != 1024*oneMB || h.share(id) != 0 {
		t.Errorf("%+v", c)
	}
	h.refused(h.do("POST", "/containers/db/update", `{"Memory":4294967296}`), "can go to containers")
}

func TestUpdateOfTheSwapAloneStaysAtTheLimit(t *testing.T) {
	h := newTestGate(t)
	id := h.container(true, fakeContainer{Name: "db", Status: "running", Memory: 512 * oneMB})
	h.do("POST", "/containers/db/update", `{"Memory":0,"MemorySwap":-1}`)
	if c := h.f.get(id); c.Memory != 512*oneMB || c.MemorySwap != 512*oneMB {
		t.Errorf("%+v", c)
	}
}

func TestAnUpdateWithoutMemoryIsLeftAlone(t *testing.T) {
	h := newTestGate(t)
	h.container(true, fakeContainer{Name: "db", Memory: 512 * oneMB})
	body := `{"Memory":0,"RestartPolicy":{"Name":"always"}}`
	h.do("POST", "/containers/db/update", body)
	if got := string(h.f.requestsTo("POST", "/containers/*/update")[0].Body); got != body {
		t.Errorf("changed: %s", got)
	}
}

func TestOtherTasksContainersKeepTheirLimits(t *testing.T) {
	for _, v := range prefixes {
		h := newTestGate(t)
		h.container(false, fakeContainer{Name: "other", Status: "running"})
		for _, body := range []string{`{"Memory":1073741824}`, `{"memoryswap":-1}`, `{"MemoryReservation":1}`} {
			h.refused(h.do("POST", v+"/containers/other/update", body), "this task")
		}
		if got := h.changes(); got != nil {
			t.Errorf("passed on: %v", got)
		}
		// docker's client sends every field, the unnamed ones as 0
		if a := h.do("POST", v+"/containers/other/update", `{"Memory":0,"MemorySwap":0,"MemoryReservation":0,"CpuShares":2}`); a.status != 200 {
			t.Errorf("%d %s", a.status, a.body)
		}
	}
}

func TestNetworksAndVolumesGetTheLabel(t *testing.T) {
	for _, v := range prefixes {
		for _, kind := range []string{"networks", "volumes"} {
			h := newTestGate(t)
			if a := h.do("POST", v+"/"+kind+"/create", `{"Name":"n","labels":{"a":"b"},"Driver":"d"}`); a.status != 201 {
				t.Fatalf("%d %s", a.status, a.body)
			}
			sent := h.sent("POST", "/"+kind+"/create")
			want := map[string]any{"Name": "n", "Driver": "d", "Labels": map[string]any{"a": "b", "optio.task": testLabel}}
			if !reflect.DeepEqual(sent, want) {
				t.Errorf("%v", sent)
			}
		}
	}
}

func TestBuildsAreRefused(t *testing.T) {
	for _, v := range prefixes {
		h := newTestGate(t)
		for _, p := range []string{"/build?t=x", "/session", "/grpc"} {
			h.refused(h.do("POST", v+p, ""), "can't be built")
		}
		if got := h.changes(); got != nil {
			t.Errorf("passed on: %v", got)
		}
	}
}

func TestUncountedBuildsPassWithOneNotice(t *testing.T) {
	for _, v := range prefixes {
		h := newTestGate(t)
		h.g.Builds = "count-not"
		for _, p := range []string{"/build", "/session", "/grpc", "/build"} {
			if a := h.do("POST", v+p, ""); a.status != 200 {
				t.Errorf("%s: %d %s", p, a.status, a.body)
			}
		}
		if n := h.g.Notes.Since(0); len(n) != 1 || n[0].Kind != "build-uncounted" {
			t.Errorf("%v", n)
		}
	}
}

func TestSwarmAndPluginsAreRefused(t *testing.T) {
	for _, v := range prefixes {
		h := newTestGate(t)
		for p, part := range map[string]string{"/services/create": "swarm", "/services/x/update": "swarm",
			"/swarm/init": "swarm", "/swarm/join": "swarm", "/plugins/pull": "plugin", "/plugins/x/enable": "plugin",
			"/plugins/create": "plugin"} {
			h.refused(h.do("POST", v+p, `{}`), part)
		}
		if got := h.changes(); got != nil {
			t.Errorf("passed on: %v", got)
		}
	}
}

func TestAllElsePassesUnchanged(t *testing.T) {
	h := newTestGate(t)
	id := h.container(false, fakeContainer{Name: "other", Status: "running"})
	for _, v := range prefixes {
		if a := h.do("GET", v+"/containers/json?all=1", ""); a.status != 200 || !strings.Contains(a.body, id) {
			t.Errorf("%d %s", a.status, a.body)
		}
		if a := h.do("GET", v+"/containers/other/json", ""); a.status != 200 {
			t.Errorf("%d %s", a.status, a.body)
		}
		if a := h.do("HEAD", v+"/_ping", ""); a.status != 200 {
			t.Errorf("%d", a.status)
		}
		if a := h.do("POST", v+"/containers/other/exec", `{"Cmd":["x"], "a":1}`); a.status != 201 {
			t.Errorf("%d %s", a.status, a.body)
		}
	}
	for _, r := range h.f.requestsTo("POST", "/containers/*/exec") {
		if string(r.Body) != `{"Cmd":["x"], "a":1}` {
			t.Errorf("%s", r.Body)
		}
	}
	if a := h.do("POST", "/containers/other/stop", ""); a.status != 204 {
		t.Errorf("%d %s", a.status, a.body)
	}
}

// An update reads the limit and sends it back: nothing else may change that
// container in between.
func TestRequestsForOneContainerGoOneAtATime(t *testing.T) {
	h := newTestGate(t)
	h.container(true, fakeContainer{Name: "db", Memory: 512 * oneMB})
	release := h.f.hold("POST", "/containers/*/start")
	done := make(chan answer, 2)
	go func() { done <- h.do("POST", "/containers/db/start", "") }()
	h.arrived("POST", "/containers/*/start")
	go func() { done <- h.do("POST", "/containers/db/update", `{"MemorySwap":-1}`) }()
	time.Sleep(100 * time.Millisecond)
	if n := len(h.f.requestsTo("POST", "/containers/*/update")); n != 0 {
		t.Error("the update did not wait for the start")
	}
	release()
	for range 2 {
		if a := <-done; a.status >= 300 {
			t.Errorf("%d %s", a.status, a.body)
		}
	}
}

func TestAStartGoesOnWhenTheClientGoes(t *testing.T) {
	h := newTestGate(t)
	id := h.container(true, fakeContainer{Name: "db", Memory: 512 * oneMB})
	release := h.f.hold("POST", "/containers/*/start")
	c := h.dial()
	io.WriteString(c, "POST /containers/db/start HTTP/1.1\r\nHost: d\r\nContent-Length: 0\r\n\r\n")
	h.arrived("POST", "/containers/*/start")
	c.Close()
	time.Sleep(100 * time.Millisecond)
	if h.share(id) != 512 || len(h.looks()) != 0 {
		t.Errorf("the claim ended with the client: %d", h.share(id))
	}
	release()
	for range 200 {
		if len(h.looks()) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if h.f.get(id).Status != "running" || h.share(id) != 512 || len(h.looks()) != 1 {
		t.Errorf("%s %d", h.f.get(id).Status, h.share(id))
	}
}

// Docker cleans a source before it mounts it.
func TestTheRealSocketUnderAnotherSpellingBecomesTheGatesOwn(t *testing.T) {
	h := newTestGate(t)
	dir, base := filepath.Split(h.f.socket)
	spellings := []string{h.f.socket + "/", h.f.socket + "/.", dir + "x/../" + base}
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	// these are not the socket, and stay as they are written
	others := []string{"/etc/", "/etc/.", "/etc/x/..", dir + "none/../other/"}
	var binds, mounts, want []string
	for _, s := range append(spellings, others...) {
		binds = append(binds, q(s+":/t"))
		mounts = append(mounts, `{"Type":"bind","Source":`+q(s)+`,"Target":"/t"}`)
		if slices.Contains(others, s) {
			want = append(want, s)
		} else {
			want = append(want, h.socket)
		}
	}
	body := `{"HostConfig":{"Binds":[` + strings.Join(binds, ",") + `],"Mounts":[` + strings.Join(mounts, ",") + `]}}`
	if a := h.do("POST", "/containers/create?name=x", body); a.status != 201 {
		t.Fatalf("%d %s", a.status, a.body)
	}
	c := h.f.get("x")
	for i, source := range want {
		if c.Binds[i] != source+":/t" {
			t.Errorf("bind %s", c.Binds[i])
		}
		if c.Mounts[i]["Source"] != source {
			t.Errorf("mount %v", c.Mounts[i]["Source"])
		}
	}
}
