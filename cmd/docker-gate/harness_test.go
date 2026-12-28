// What the proxy's tests share: a gate on a socket of its own before the fake
// Docker, and a Look that only records, since watch.go has the real one.

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type testGate struct {
	t      *testing.T
	f      *fakeDocker
	lim    *fakeLimiter
	g      *Gate
	socket string
	mu     sync.Mutex
	looked []string
}

const testLabel = "task-1"

func newTestGate(t *testing.T) *testGate {
	t.Helper()
	f := newFakeDocker(t)
	lim := &fakeLimiter{use: 100, agent: 4096}
	socket := filepath.Join(shortDir(t), "d")
	h := &testGate{t: t, f: f, lim: lim, socket: socket}
	h.g = &Gate{Docker: NewDocker(f.socket), Label: testLabel, Upstream: f.socket, Own: socket,
		Builds: "refuse", Notes: &Notes{}, Ledger: NewLedger(4096, lim)}
	h.g.look = func(_ context.Context, id string) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.looked = append(h.looked, id)
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h.g}
	go srv.Serve(l)
	t.Cleanup(func() { l.Close(); srv.Close() })
	return h
}

// share is what the ledger holds for the container.
func (h *testGate) share(id string) int {
	for _, held := range h.g.Ledger.Snapshot().Held {
		if held.ID == id {
			return held.MB
		}
	}
	return 0
}

func (h *testGate) looks() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.looked...)
}

// container puts one in; ours: with the task's label.
func (h *testGate) container(ours bool, c fakeContainer) string {
	if ours {
		c.Labels = map[string]string{"optio.task": testLabel}
	}
	return h.f.add(c)
}

type answer struct {
	status int
	body   string
}

// do sends one request on a connection of its own. path is sent as it is.
func (h *testGate) do(method, path, body string) answer {
	h.t.Helper()
	head := method + " " + path + " HTTP/1.1\r\nHost: docker\r\nConnection: close\r\nContent-Type: application/json\r\n" +
		"Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n"
	return h.raw(method, head+body)
}

func (h *testGate) raw(method, request string) answer {
	h.t.Helper()
	c := h.dial()
	defer c.Close()
	go io.WriteString(c, request)
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: method})
	if err != nil {
		h.t.Fatalf("%.60q: no answer: %v", request, err)
	}
	b, _ := io.ReadAll(resp.Body)
	return answer{resp.StatusCode, string(b)}
}

func (h *testGate) dial() *net.UnixConn {
	h.t.Helper()
	c, err := net.Dial("unix", h.socket)
	if err != nil {
		h.t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(20 * time.Second))
	h.t.Cleanup(func() { c.Close() })
	return c.(*net.UnixConn)
}

// refused checks a refusal and that nothing but reading reached Docker.
func (h *testGate) refused(a answer, part string) {
	h.t.Helper()
	var m struct{ Message string }
	json.Unmarshal([]byte(a.body), &m)
	if a.status != 403 || !strings.HasPrefix(m.Message, "optio: ") || !strings.Contains(m.Message, part) {
		h.t.Errorf("want 403 %q, got %d %s", part, a.status, a.body)
	}
}

func (h *testGate) changes() (out []string) {
	for _, r := range h.f.requests() {
		if r.Method != "GET" && r.Method != "HEAD" {
			out = append(out, r.Method+" "+r.Path)
		}
	}
	return out
}

var prefixes = []string{"", "/v1.45"}

// arrived waits until Docker has such a request.
func (h *testGate) arrived(method, pattern string) {
	h.t.Helper()
	for range 500 {
		if len(h.f.requestsTo(method, pattern)) > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("no %s %s reached Docker", method, pattern)
}
