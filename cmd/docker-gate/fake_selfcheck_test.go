// The fake Docker is what the other tests stand on; these hold it to what they
// expect of it.

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func call(t *testing.T, f *fakeDocker, method, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, "http://docker"+path, strings.NewReader(body))
	res, err := f.client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func want(t *testing.T, f *fakeDocker, method, path, body string, code int, parts ...string) string {
	t.Helper()
	got, text := call(t, f, method, path, body)
	if got != code {
		t.Fatalf("%s %s: %d %s, want %d", method, path, got, text, code)
	}
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Fatalf("%s %s: %q lacks %q", method, path, text, p)
		}
	}
	return text
}

func nextEvent(t *testing.T, d *json.Decoder) (string, string) {
	t.Helper()
	var e struct {
		Action string
		Actor  struct {
			ID         string
			Attributes map[string]string
		}
	}
	if err := d.Decode(&e); err != nil {
		t.Fatal(err)
	}
	return e.Action, e.Actor.Attributes["name"]
}

func TestFakeContainers(t *testing.T) {
	f := newFakeDocker(t)
	events, err := f.client().Get("http://docker/events?filters=" + `%7B%22label%22%3A%5B%22optio.task%3Dv%22%5D%7D`)
	if err != nil {
		t.Fatal(err)
	}
	defer events.Body.Close()
	ev := json.NewDecoder(events.Body)

	want(t, f, "POST", "/containers/create?name=other", `{}`, 201)
	text := want(t, f, "POST", "/v1.45/containers/create?name=db", `{"Image":"x","Labels":{"optio.task":"v"},"HostConfig":{"Memory":1048576000,"MemorySwap":1048576000,"AutoRemove":false,"RestartPolicy":{"Name":"always"}}}`, 201)
	var made struct{ Id string }
	json.Unmarshal([]byte(text), &made)
	if len(made.Id) != 64 {
		t.Fatalf("id %q", made.Id)
	}
	if a, n := nextEvent(t, ev); a != "create" || n != "db" {
		t.Fatal(a, n)
	}
	for _, ref := range []string{"db", made.Id, made.Id[:12]} {
		want(t, f, "GET", "/containers/"+ref+"/json", "", 200, `"Id":"`+made.Id+`"`, `"Status":"created"`,
			`"Memory":1048576000`, `"MemorySwap":1048576000`, `"MemoryReservation":0`, `"AutoRemove":false`,
			`"Name":"always"`, `"optio.task":"v"`, `"StartedAt":"0001-01-01T00:00:00Z"`)
	}
	want(t, f, "GET", "/containers/json?all=1&filters="+`%7B%22label%22%3A%5B%22optio.task%3Dv%22%5D%7D`, "", 200, `"/db"`)
	if _, text := call(t, f, "GET", "/containers/json?all=1&filters="+`%7B%22label%22%3A%5B%22optio.task%3Dv%22%5D%7D`, ""); strings.Contains(text, "/other") {
		t.Fatal(text)
	}
	if _, text := call(t, f, "GET", "/containers/json", ""); text != "[]\n" {
		t.Fatal("not running ones listed without all: " + text)
	}
	want(t, f, "POST", "/containers/db/start", "", 204)
	want(t, f, "POST", "/containers/db/start", "", 304)
	want(t, f, "POST", "/containers/db/update", `{"Memory":2097152000}`, 409, "memoryswap")
	want(t, f, "POST", "/containers/db/update", `{"Memory":2097152000,"MemorySwap":2097152000}`, 200)
	want(t, f, "POST", "/containers/db/pause", "", 204)
	want(t, f, "POST", "/containers/db/unpause", "", 204)
	want(t, f, "DELETE", "/containers/db", "", 409)
	for _, a := range []string{"start", "update", "pause", "unpause"} {
		if got, _ := nextEvent(t, ev); got != a {
			t.Fatal(got, a)
		}
	}

	f.RestartAfter = 20 * time.Millisecond
	f.die("db", true)
	if s := f.get("db").Status; s != "restarting" {
		t.Fatal(s)
	}
	for _, a := range []string{"die", "start"} {
		if got, _ := nextEvent(t, ev); got != a {
			t.Fatal(got, a)
		}
	}
	f.oom("db")
	if a, _ := nextEvent(t, ev); a != "oom" || f.get("db").Status != "running" {
		t.Fatal(a)
	}
	want(t, f, "POST", "/containers/db/stop?t=0", "", 204)
	want(t, f, "POST", "/containers/db/kill", "", 409)
	want(t, f, "DELETE", "/containers/db?force=1", "", 204)
	want(t, f, "GET", "/containers/db/json", "", 404, "No such container")

	want(t, f, "POST", "/networks/create", `{"Name":"n","Labels":{"optio.task":"v"}}`, 201)
	want(t, f, "GET", "/networks?filters="+`%7B%22label%22%3A%5B%22optio.task%3Dv%22%5D%7D`, "", 200, `"Name":"n"`)
	want(t, f, "DELETE", "/networks/n", "", 204)
	want(t, f, "POST", "/volumes/create", `{"Name":"vol"}`, 201, `"vol"`)
	want(t, f, "POST", "/services/create", `{}`, 200)

	if n := len(f.requestsTo("POST", "/containers/*/start")); n != 2 {
		t.Fatal(n)
	}
	if r := f.requestsTo("POST", "/containers/create")[1]; !r.Versioned || !strings.Contains(string(r.Body), `"Image":"x"`) || r.Query.Get("name") != "db" {
		t.Fatal(r)
	}
}

func TestFakeWaitFailuresHoldsAndRestarts(t *testing.T) {
	f := newFakeDocker(t)
	id := f.add(fakeContainer{Name: "a", Status: "running", Memory: 1 << 28, Restart: "always"})
	other := f.add(fakeContainer{Name: "b", Status: "running"})

	res, err := f.client().Post("http://docker/containers/a/wait?condition=next-exit", "", nil)
	if err != nil {
		t.Fatal(err) // the head comes before anything happens
	}
	f.die("a", false)
	b, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(b), `"StatusCode":137`) {
		t.Fatal(string(b))
	}

	clear := f.fail("POST", "/containers/*/start", 500, "boom")
	want(t, f, "POST", "/containers/a/start", "", 500, "boom")
	clear()
	release := f.hold("POST", "/containers/*/start")
	done := make(chan int)
	go func() { c, _ := call(t, f, "POST", "/containers/a/start", ""); done <- c }()
	select {
	case <-done:
		t.Fatal("not held")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	if c := <-done; c != 204 {
		t.Fatal(c)
	}

	ev, err := f.client().Get("http://docker/events")
	if err != nil {
		t.Fatal(err)
	}
	f.restartDaemon()
	if _, err := io.ReadAll(ev.Body); err != nil {
		t.Log(err)
	}
	if f.get(id).Status != "running" || f.get(other).Status != "exited" {
		t.Fatal(f.get(id).Status, f.get(other).Status)
	}
	f.down()
	if _, err := net.Dial("unix", f.socket); err == nil {
		t.Fatal("still there")
	}
	f.up()
	want(t, f, "GET", "/_ping", "", 200, "OK")

	f.Handle("GET", "/containers/*/logs", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "mine") })
	want(t, f, "GET", "/v1.45/containers/a/logs", "", 200, "mine")
}

func TestFakeAttachAndExec(t *testing.T) {
	f := newFakeDocker(t)
	f.add(fakeContainer{Name: "a", Status: "running"})
	_, text := call(t, f, "POST", "/containers/a/exec", `{"Cmd":["true"]}`)
	var exec struct{ Id string }
	json.Unmarshal([]byte(text), &exec)
	want(t, f, "POST", "/exec/"+exec.Id+"/start", `{"Detach":true}`, 200)

	for _, c := range []struct{ path, upgrade, status, body string }{
		{"/containers/a/attach?stream=1&stdin=1&stdout=1", "Connection: Upgrade\r\nUpgrade: tcp\r\n", "101", ""},
		{"/containers/a/attach?stream=1&stdin=1&stdout=1", "", "200", ""},
		{"/v1.45/exec/" + exec.Id + "/start", "Connection: Upgrade\r\nUpgrade: tcp\r\n", "101", `{"Detach":false}`},
	} {
		conn, err := net.Dial("unix", f.socket)
		if err != nil {
			t.Fatal(err)
		}
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		// input follows the request at once: what is buffered already must reach the container
		fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: d\r\n%sContent-Length: %d\r\n\r\n%sinput", c.path, c.upgrade, len(c.body), c.body)
		conn.(*net.UnixConn).CloseWrite()
		br := bufio.NewReader(conn)
		res, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(res.Status, c.status) || res.Header.Get("Content-Type") != "application/vnd.docker.raw-stream" {
			t.Fatal(res.Status, res.Header)
		}
		b, err := io.ReadAll(br)
		if err != nil || string(b) != "input" {
			t.Fatalf("%q %v", b, err)
		}
		conn.Close()
	}
}

func TestFakeLimiter(t *testing.T) {
	l := &fakeLimiter{use: 100}
	var _ Limiter = l
	l.SetAgentMB(5)
	l.setErr = io.EOF
	if err := l.SetAgentMB(6); err != io.EOF {
		t.Fatal(err)
	}
	if u, _ := l.UseMB(); u != 100 || fmt.Sprint(l.calls()) != "[5 6]" || l.agentMB() != 5 {
		t.Fatal(u, l.calls(), l.agentMB())
	}
}
