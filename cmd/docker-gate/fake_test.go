// The fake Docker and the fake limiter that the tests of this program use.
//
//	f := newFakeDocker(t)      // listens on the unix socket f.socket until the test ends
//	f.client()                 // an *http.Client that talks to it ("http://docker/...")
//
// Containers live in memory. A test makes them through the API or with
// f.add(fakeContainer{Name: "db", Status: "running", Memory: 1 << 30}) and looks
// with f.get(ref) / changes with f.set(ref, fn). Wherever a ref is taken, the
// full id, a unique prefix of it and the name (with or without "/") all work.
// Memory, MemorySwap and Reservation are in bytes, as Docker's.
//
// Served, with or without /v1.xx: _ping, version; containers create, list (all,
// filters label/status/id/name), inspect, start, stop, kill, restart, pause,
// unpause, update, wait (its head at once), delete; attach, exec create, exec
// start (101 with "Upgrade", else 200, both a raw stream; {"Detach":true}: an
// ordinary answer), exec inspect and resize; events (filters label, event, type,
// container); networks create, list, inspect, delete; volumes create, list,
// delete; build, session, grpc, services, swarm, plugins and images/load answer
// an empty 200. Anything else: 404.
//
// What happens to containers by itself:
//   - f.die(ref, restart): the main program ends (137). restart: the status is
//     "restarting", and f.RestartAfter later (300 ms; below 0: never, call
//     f.start(ref)) it runs again, with "die" and then "start" as events. Not
//     restart: "exited", and gone if AutoRemove.
//   - f.oom(ref): an "oom" event; the container runs on.
//   - f.start(ref), f.stop(ref): somebody else starts or stops it.
//   - f.restartDaemon(): every stream and connection is cut, the containers with
//     a restart policy run afterwards, the others don't, and no event says so.
//     f.down() and f.up() are its two halves, for "Docker is away".
//
// Making things go wrong, by method and path without the version, "*" standing
// for one part of the path:
//   - clear := f.fail("POST", "/containers/*/start", 500, "boom")
//   - release := f.hold("POST", "/containers/*/stop")  // it waits for release()
//   - f.Handle("GET", "/containers/*/logs", handler)    // instead of the fake's own
//
// f.Stream says what an attached container or exec does with its two directions;
// the default sends the input back and closes at its end.
//
// f.requests() and f.requestsTo(method, pattern) give what arrived, in order,
// with the body (the first 4 MB), its length and its SHA-256. A handler of
// f.Handle gets the request unread: the record fills as it reads.
//
// l := &fakeLimiter{use: 100} records every SetAgentMB (l.calls(), l.agentMB())
// and answers UseMB with use; setErr, useErr and onSet make it fail or call back.
//
// Sockets need short paths: shortDir(t) makes a folder under
// $DOCKER_GATE_TEST_DIR, or else under $TMPDIR.

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const fakeBodyKept = 4 << 20

type fakeContainer struct {
	ID, Name, Status                string
	Labels                          map[string]string
	Memory, MemorySwap, Reservation int64
	AutoRemove                      bool
	Restart                         string // the restart policy's name
	RestartCount                    int
	StartedAt                       time.Time // zero: never started
	OOMKilled                       bool
	Pid                             int
	ExitCode                        int
	Image                           string
	Binds                           []string
	Mounts                          []map[string]any
	ExecIDs                         []string // the execs that run in it
	Used, Cache                     int64    // memory: what stats says

	exits int
}

type fakeNetwork struct {
	ID, Name string
	Labels   map[string]string
}

type fakeExec struct {
	ID, Container string
}

type fakeRequest struct {
	Method    string
	Path      string // without the version
	Versioned bool
	Query     url.Values
	Header    http.Header
	Body      []byte
	Len       int64
	Sum       [32]byte

	hash hash.Hash
}

// fakeStream is one attach or exec that has become a stream.
type fakeStream struct {
	Kind      string // "attach" or "exec"
	Container string // full id
	In        io.Reader
	Out       io.Writer
	conn      net.Conn
}

// CloseWrite ends the output; the input can still be read.
func (s *fakeStream) CloseWrite() {
	if u, ok := s.conn.(*net.UnixConn); ok {
		u.CloseWrite()
	}
}

type fakeRule struct {
	method, pattern string
	status          int
	message         string
	gate            chan struct{}
	handler         http.HandlerFunc
}

type fakeSub struct {
	filters map[string][]string
	events  chan []byte
}

type fakeDocker struct {
	socket       string
	RestartAfter time.Duration
	Stream       func(*fakeStream)

	t          testing.TB
	mu         sync.Mutex
	srv        *http.Server
	listener   net.Listener
	containers map[string]*fakeContainer
	order      []string
	execs      map[string]*fakeExec
	networks   []*fakeNetwork
	volumes    []*fakeNetwork
	reqs       []*fakeRequest
	fails      []*fakeRule
	holds      []*fakeRule
	handlers   []*fakeRule
	subs       map[*fakeSub]bool
	hijacked   map[net.Conn]bool
	changed    chan struct{} // closed and replaced at every change of a container
}

// shortDir makes a folder whose unix sockets (names of one letter) have a path
// that fits.
func shortDir(t testing.TB) string {
	t.Helper()
	base := os.Getenv("DOCKER_GATE_TEST_DIR")
	if base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "g"+fakeID()[:4])
	if len(dir)+2 > 107 {
		t.Fatalf("%s is too long for unix sockets: set DOCKER_GATE_TEST_DIR to a shorter folder", dir)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func fakeID() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func newFakeDocker(t testing.TB) *fakeDocker {
	t.Helper()
	f := &fakeDocker{t: t, socket: filepath.Join(shortDir(t), "s"), RestartAfter: 300 * time.Millisecond,
		Stream:     func(s *fakeStream) { io.Copy(s.Out, s.In) },
		containers: map[string]*fakeContainer{}, execs: map[string]*fakeExec{},
		subs: map[*fakeSub]bool{}, hijacked: map[net.Conn]bool{}, changed: make(chan struct{})}
	f.up()
	t.Cleanup(func() {
		f.mu.Lock()
		for _, h := range f.holds {
			closeOnce(h.gate)
		}
		f.holds = nil
		f.mu.Unlock()
		f.down()
	})
	return f
}

func closeOnce(c chan struct{}) {
	select {
	case <-c:
	default:
		close(c)
	}
}

func (f *fakeDocker) client() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", f.socket)
		}}}
}

// up listens on the socket.
func (f *fakeDocker) up() {
	l, err := net.Listen("unix", f.socket)
	if err != nil {
		f.t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.srv, f.listener = &http.Server{Handler: f}, l
	go f.srv.Serve(l)
}

// down cuts everything and takes the socket away.
func (f *fakeDocker) down() {
	f.mu.Lock()
	srv, l := f.srv, f.listener
	f.srv, f.listener = nil, nil
	for s := range f.subs {
		close(s.events)
		delete(f.subs, s)
	}
	for c := range f.hijacked {
		c.Close()
		delete(f.hijacked, c)
	}
	f.mu.Unlock()
	if srv != nil {
		l.Close() // Serve may not have taken it over yet
		srv.Close()
	}
}

func (f *fakeDocker) restartDaemon() {
	f.down()
	f.mu.Lock()
	for _, id := range slices.Clone(f.order) {
		c := f.containers[id]
		was := c.Status == "running" || c.Status == "restarting" || c.Status == "paused"
		back := c.Restart == "always" && !c.StartedAt.IsZero() ||
			was && (c.Restart == "unless-stopped" || c.Restart == "on-failure")
		switch {
		case back:
			c.Status, c.StartedAt = "running", time.Now()
		case was:
			c.Status, c.ExitCode = "exited", 255
			c.exits++
			if c.AutoRemove {
				f.forget(c)
			}
		}
	}
	f.bump()
	f.mu.Unlock()
	f.up()
}

// ---- state; the functions from here to "for tests" want f.mu held.

func (f *fakeDocker) bump() {
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *fakeDocker) find(ref string) *fakeContainer {
	ref = strings.TrimPrefix(ref, "/")
	if c := f.containers[ref]; c != nil {
		return c
	}
	for _, c := range f.containers {
		if c.Name == ref {
			return c
		}
	}
	var found []*fakeContainer
	for id, c := range f.containers {
		if ref != "" && strings.HasPrefix(id, ref) {
			found = append(found, c)
		}
	}
	if len(found) == 1 {
		return found[0]
	}
	return nil
}

func (f *fakeDocker) insert(c *fakeContainer) {
	if c.ID == "" {
		c.ID = fakeID()
	}
	if c.Name == "" {
		c.Name = "c" + c.ID[:8]
	}
	if c.Status == "" {
		c.Status = "created"
	}
	if c.Labels == nil {
		c.Labels = map[string]string{}
	}
	if c.Status != "created" && c.StartedAt.IsZero() {
		c.StartedAt = time.Now()
	}
	f.containers[c.ID] = c
	f.order = append(f.order, c.ID)
}

func (f *fakeDocker) forget(c *fakeContainer) {
	delete(f.containers, c.ID)
	f.order = slices.DeleteFunc(f.order, func(id string) bool { return id == c.ID })
}

func matchLabels(filter []string, labels map[string]string) bool {
	for _, want := range filter {
		k, v, hasValue := strings.Cut(want, "=")
		got, ok := labels[k]
		if !ok || hasValue && got != v {
			return false
		}
	}
	return true
}

func (f *fakeDocker) emit(action string, c *fakeContainer) {
	attrs := map[string]string{"name": c.Name}
	for k, v := range c.Labels {
		attrs[k] = v
	}
	if action == "die" {
		attrs["exitCode"] = strconv.Itoa(c.ExitCode)
	}
	now := time.Now()
	line, _ := json.Marshal(map[string]any{"Type": "container", "Action": action, "status": action, "id": c.ID,
		"Actor": map[string]any{"ID": c.ID, "Attributes": attrs}, "time": now.Unix(), "timeNano": now.UnixNano()})
	for s := range f.subs {
		has := func(key, v string) bool { return len(s.filters[key]) == 0 || slices.Contains(s.filters[key], v) }
		if !matchLabels(s.filters["label"], c.Labels) || !has("event", action) || !has("type", "container") ||
			len(s.filters["container"]) > 0 && !has("container", c.ID) && !has("container", c.Name) {
			continue
		}
		select {
		case s.events <- append(line, '\n'):
		default:
			f.t.Error("fake Docker: an event reader does not keep up")
		}
	}
	f.bump()
}

func (f *fakeDocker) run(c *fakeContainer) {
	c.Status, c.StartedAt, c.OOMKilled = "running", time.Now(), false
	f.emit("start", c)
}

// exit ends the main program; then removes an AutoRemove container unless it
// is to be restarted.
func (f *fakeDocker) exit(c *fakeContainer, status string, code int) {
	c.Status, c.ExitCode = status, code
	c.exits++
	f.emit("die", c)
	if status == "exited" && c.AutoRemove {
		f.forget(c)
		f.emit("destroy", c)
	}
}

func holding(status string) bool {
	return status == "running" || status == "paused" || status == "restarting"
}

// ---- for tests

// add puts a container in without an event and returns its id.
func (f *fakeDocker) add(c fakeContainer) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.insert(&c)
	f.bump()
	return c.ID
}

// get returns a copy; Status "" when there is none.
func (f *fakeDocker) get(ref string) fakeContainer {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.find(ref); c != nil {
		return *c
	}
	return fakeContainer{}
}

func (f *fakeDocker) with(ref string, fn func(*fakeContainer)) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.find(ref)
	if c == nil {
		f.t.Errorf("fake Docker: no container %q", ref)
		return
	}
	fn(c)
}

// set changes a container without an event.
func (f *fakeDocker) set(ref string, fn func(*fakeContainer)) {
	f.with(ref, func(c *fakeContainer) { fn(c); f.bump() })
}

func (f *fakeDocker) start(ref string) { f.with(ref, f.run) }

func (f *fakeDocker) stop(ref string) {
	f.with(ref, func(c *fakeContainer) { f.exit(c, "exited", 0) })
}

func (f *fakeDocker) die(ref string, restart bool) {
	f.with(ref, func(c *fakeContainer) {
		if !restart {
			f.exit(c, "exited", 137)
			return
		}
		f.exit(c, "restarting", 137)
		if f.RestartAfter < 0 {
			return
		}
		id, exits := c.ID, c.exits
		timer := time.AfterFunc(f.RestartAfter, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			if c := f.containers[id]; c != nil && c.Status == "restarting" && c.exits == exits {
				c.RestartCount++
				f.run(c)
			}
		})
		f.t.Cleanup(func() { timer.Stop() })
	})
}

func (f *fakeDocker) oom(ref string) {
	f.with(ref, func(c *fakeContainer) { c.OOMKilled = true; f.emit("oom", c) })
}

func (f *fakeDocker) rule(list *[]*fakeRule, r *fakeRule) (remove func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	*list = append(*list, r)
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		*list = slices.DeleteFunc(*list, func(x *fakeRule) bool { return x == r })
	}
}

func (f *fakeDocker) fail(method, pattern string, status int, message string) (clear func()) {
	return f.rule(&f.fails, &fakeRule{method: method, pattern: pattern, status: status, message: message})
}

func (f *fakeDocker) hold(method, pattern string) (release func()) {
	r := &fakeRule{method: method, pattern: pattern, gate: make(chan struct{})}
	remove := f.rule(&f.holds, r)
	return func() {
		remove()
		f.mu.Lock()
		defer f.mu.Unlock()
		closeOnce(r.gate)
	}
}

func (f *fakeDocker) Handle(method, pattern string, h http.HandlerFunc) {
	f.rule(&f.handlers, &fakeRule{method: method, pattern: pattern, handler: h})
}

func (r *fakeRule) matches(method, p string) bool {
	ok, _ := path.Match(r.pattern, p)
	return ok && r.method == method
}

func (f *fakeDocker) requests() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeRequest, len(f.reqs))
	for i, r := range f.reqs {
		out[i] = *r
		out[i].Body = slices.Clone(r.Body)
		r.hash.Sum(out[i].Sum[:0])
	}
	return out
}

func (f *fakeDocker) requestsTo(method, pattern string) []fakeRequest {
	rule := &fakeRule{method: method, pattern: pattern}
	return slices.DeleteFunc(f.requests(), func(r fakeRequest) bool { return !rule.matches(r.Method, r.Path) })
}

// ---- the server

type recording struct {
	io.ReadCloser
	f   *fakeDocker
	rec *fakeRequest
}

func (r recording) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	r.rec.Len += int64(n)
	r.rec.hash.Write(p[:n])
	if room := fakeBodyKept - len(r.rec.Body); room > 0 {
		r.rec.Body = append(r.rec.Body, p[:min(n, room)]...)
	}
	return n, err
}

var versionPrefix = regexp.MustCompile(`^/v[0-9]+\.[0-9]+`)

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		json.NewEncoder(w).Encode(v)
	}
}

func refuse(w http.ResponseWriter, status int, message string) {
	reply(w, status, map[string]string{"message": message})
}

func parseFilters(q url.Values) map[string][]string {
	var raw map[string]json.RawMessage
	json.Unmarshal([]byte(q.Get("filters")), &raw)
	out := map[string][]string{}
	for k, v := range raw {
		var list []string
		if json.Unmarshal(v, &list) != nil {
			var set map[string]bool
			json.Unmarshal(v, &set)
			for s := range set {
				list = append(list, s)
			}
		}
		out[k] = list
	}
	return out
}

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := versionPrefix.ReplaceAllString(r.URL.Path, "")
	rec := &fakeRequest{Method: r.Method, Path: p, Versioned: p != r.URL.Path, Query: r.URL.Query(),
		Header: r.Header.Clone(), hash: sha256.New()}
	r.Body = recording{r.Body, f, rec}

	f.mu.Lock()
	f.reqs = append(f.reqs, rec)
	var gates []chan struct{}
	for _, h := range f.holds {
		if h.matches(r.Method, p) {
			gates = append(gates, h.gate)
		}
	}
	f.mu.Unlock()
	for _, g := range gates {
		select {
		case <-g:
		case <-r.Context().Done():
			return
		}
	}

	f.mu.Lock()
	var failure, handler *fakeRule
	for _, x := range f.fails {
		if x.matches(r.Method, p) {
			failure = x
		}
	}
	for _, x := range f.handlers {
		if x.matches(r.Method, p) {
			handler = x
		}
	}
	f.mu.Unlock()
	if failure != nil {
		io.Copy(io.Discard, r.Body)
		refuse(w, failure.status, failure.message)
		return
	}
	if handler != nil {
		handler.handler(w, r)
		return
	}

	var body []byte
	chunk := make([]byte, 32<<10)
	for {
		n, err := r.Body.Read(chunk)
		if len(body) < fakeBodyKept {
			body = append(body, chunk[:n]...)
		}
		if err != nil {
			break
		}
	}
	f.route(w, r, strings.Split(strings.TrimPrefix(p, "/"), "/"), body)
}

func (f *fakeDocker) route(w http.ResponseWriter, r *http.Request, parts []string, body []byte) {
	what := r.Method + " " + parts[0]
	switch {
	case parts[0] == "_ping":
		w.Header().Set("Api-Version", "1.45")
		io.WriteString(w, "OK")
	case what == "GET version":
		reply(w, 200, map[string]string{"ApiVersion": "1.45", "Version": "fake"})
	case what == "GET events":
		f.events(w, r)
	case parts[0] == "containers":
		f.containersRoute(w, r, parts[1:], body)
	case parts[0] == "exec" && len(parts) == 3:
		f.execRoute(w, r, parts[1], parts[2], body)
	case parts[0] == "networks" || parts[0] == "volumes":
		f.thingsRoute(w, r, parts, body)
	case slices.Contains([]string{"build", "session", "grpc", "services", "swarm", "plugins"}, parts[0]),
		what == "POST images" && len(parts) == 2 && parts[1] == "load":
		reply(w, 200, map[string]any{})
	default:
		refuse(w, 404, "page not found")
	}
}

func (f *fakeDocker) events(w http.ResponseWriter, r *http.Request) {
	s := &fakeSub{filters: parseFilters(r.URL.Query()), events: make(chan []byte, 1000)}
	f.mu.Lock()
	f.subs[s] = true
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.subs, s)
		f.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	rc := http.NewResponseController(w)
	rc.Flush()
	for {
		select {
		case line, ok := <-s.events:
			if !ok {
				return
			}
			w.Write(line)
			rc.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

type fakeHostConfig struct {
	Memory, MemorySwap, MemoryReservation int64
	AutoRemove                            bool
	RestartPolicy                         struct {
		Name              string
		MaximumRetryCount int
	}
	Binds  []string
	Mounts []map[string]any
}

func (f *fakeDocker) create(w http.ResponseWriter, r *http.Request, body []byte) {
	var in struct {
		Image      string
		Labels     map[string]string
		HostConfig fakeHostConfig
	}
	if err := json.Unmarshal(body, &in); err != nil {
		refuse(w, 400, err.Error())
		return
	}
	h := in.HostConfig
	if h.Memory > 0 && h.MemoryReservation > h.Memory {
		refuse(w, 400, "Minimum memory limit can not be less than memory reservation limit")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	name := strings.TrimPrefix(r.URL.Query().Get("name"), "/")
	for _, c := range f.containers {
		if name != "" && c.Name == name {
			refuse(w, 409, `Conflict. The container name "/`+name+`" is already in use`)
			return
		}
	}
	c := &fakeContainer{Name: name, Image: in.Image, Labels: in.Labels, Memory: h.Memory, MemorySwap: h.MemorySwap,
		Reservation: h.MemoryReservation, AutoRemove: h.AutoRemove, Restart: h.RestartPolicy.Name,
		Binds: h.Binds, Mounts: h.Mounts}
	f.insert(c)
	f.emit("create", c)
	reply(w, 201, map[string]any{"Id": c.ID, "Warnings": []string{}})
}

func (f *fakeDocker) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filters := parseFilters(q)
	all := q.Get("all") == "1" || q.Get("all") == "true"
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []map[string]any{}
	for _, id := range f.order {
		c := f.containers[id]
		if !all && len(filters["status"]) == 0 && c.Status != "running" && c.Status != "paused" && c.Status != "restarting" ||
			len(filters["status"]) > 0 && !slices.Contains(filters["status"], c.Status) ||
			len(filters["id"]) > 0 && !slices.ContainsFunc(filters["id"], func(p string) bool { return strings.HasPrefix(c.ID, p) }) ||
			len(filters["name"]) > 0 && !slices.ContainsFunc(filters["name"], func(p string) bool { return strings.Contains(c.Name, p) }) ||
			!matchLabels(filters["label"], c.Labels) {
			continue
		}
		// as Docker: no limits and no restart policy here
		out = append(out, map[string]any{"Id": c.ID, "Names": []string{"/" + c.Name}, "State": c.Status,
			"Status": c.Status, "Labels": c.Labels, "Image": c.Image, "HostConfig": map[string]any{"NetworkMode": "default"}})
	}
	reply(w, 200, out)
}

func inspect(c *fakeContainer) map[string]any {
	h := fakeHostConfig{Memory: c.Memory, MemorySwap: c.MemorySwap, MemoryReservation: c.Reservation,
		AutoRemove: c.AutoRemove, Binds: c.Binds, Mounts: c.Mounts}
	h.RestartPolicy.Name = c.Restart
	started := "0001-01-01T00:00:00Z"
	if !c.StartedAt.IsZero() {
		started = c.StartedAt.UTC().Format(time.RFC3339Nano)
	}
	return map[string]any{"Id": c.ID, "Name": "/" + c.Name, "RestartCount": c.RestartCount, "HostConfig": h, "ExecIDs": c.ExecIDs,
		"Config": map[string]any{"Labels": c.Labels, "Image": c.Image},
		"State": map[string]any{"Status": c.Status, "Running": holding(c.Status), "Paused": c.Status == "paused",
			"Restarting": c.Status == "restarting", "OOMKilled": c.OOMKilled, "Pid": c.Pid, "ExitCode": c.ExitCode, "StartedAt": started}}
}

func (f *fakeDocker) containersRoute(w http.ResponseWriter, r *http.Request, parts []string, body []byte) {
	switch {
	case r.Method == "POST" && len(parts) == 1 && parts[0] == "create":
		f.create(w, r, body)
		return
	case r.Method == "GET" && len(parts) == 1 && parts[0] == "json":
		f.list(w, r)
		return
	case len(parts) == 0:
		refuse(w, 404, "page not found")
		return
	}
	action := r.Method
	if len(parts) == 2 {
		action += " " + parts[1]
	}
	switch action {
	case "POST wait":
		f.wait(w, r, parts[0])
		return
	case "POST attach":
		f.mu.Lock()
		c := f.find(parts[0])
		f.mu.Unlock()
		if c != nil {
			f.attach(w, r, "attach", c.ID)
			return
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.find(parts[0])
	if c == nil {
		refuse(w, 404, "No such container: "+parts[0])
		return
	}
	done := func() { w.WriteHeader(204) }
	switch action {
	case "GET json":
		reply(w, 200, inspect(c))
	case "GET stats":
		if !holding(c.Status) {
			reply(w, 200, map[string]any{"memory_stats": map[string]any{}})
			return
		}
		reply(w, 200, map[string]any{"memory_stats": map[string]any{"usage": c.Used,
			"stats": map[string]any{"inactive_file": c.Cache}}})
	case "POST start":
		switch {
		case c.Status == "running":
			w.WriteHeader(304)
		case c.Status == "paused":
			refuse(w, 409, "cannot start a paused container, try unpause instead")
		default:
			f.run(c)
			done()
		}
	case "POST stop":
		if !holding(c.Status) {
			w.WriteHeader(304)
			return
		}
		f.emit("kill", c)
		f.exit(c, "exited", 137)
		f.emit("stop", c)
		done()
	case "POST kill":
		if !holding(c.Status) {
			refuse(w, 409, "Container "+c.ID+" is not running")
			return
		}
		f.emit("kill", c)
		f.exit(c, "exited", 137)
		done()
	case "POST restart":
		if holding(c.Status) {
			f.emit("kill", c)
			f.exit(c, "restarting", 137) // not "exited": an AutoRemove one stays
			f.emit("stop", c)
		}
		f.run(c)
		f.emit("restart", c)
		done()
	case "POST pause":
		if c.Status != "running" {
			refuse(w, 409, "Container "+c.ID+" is not running")
			return
		}
		c.Status = "paused"
		f.emit("pause", c)
		done()
	case "POST unpause":
		if c.Status != "paused" {
			refuse(w, 409, "Container "+c.ID+" is not paused")
			return
		}
		c.Status = "running"
		f.emit("unpause", c)
		done()
	case "POST update":
		var h fakeHostConfig
		if err := json.Unmarshal(body, &h); err != nil {
			refuse(w, 400, err.Error())
			return
		}
		if h.Memory > 0 && h.MemorySwap == 0 && c.MemorySwap > 0 && h.Memory > c.MemorySwap {
			refuse(w, 409, "Memory limit should be smaller than already set memoryswap limit, update the memoryswap at the same time")
			return
		}
		if h.Memory > 0 {
			c.Memory = h.Memory
		}
		if h.MemorySwap != 0 {
			c.MemorySwap = h.MemorySwap
		}
		if h.MemoryReservation > 0 {
			c.Reservation = h.MemoryReservation
		}
		if h.RestartPolicy.Name != "" {
			c.Restart = h.RestartPolicy.Name
		}
		f.emit("update", c)
		reply(w, 200, map[string]any{"Warnings": []string{}})
	case "DELETE":
		force := r.URL.Query().Get("force")
		if holding(c.Status) {
			if force != "1" && force != "true" {
				refuse(w, 409, "cannot remove a running container: stop it first or force remove it")
				return
			}
			f.emit("kill", c)
			c.AutoRemove = false
			f.exit(c, "exited", 137)
		}
		f.forget(c)
		f.emit("destroy", c)
		done()
	case "POST exec":
		if c.Status != "running" {
			refuse(w, 409, "Container "+c.ID+" is not running")
			return
		}
		e := &fakeExec{ID: fakeID(), Container: c.ID}
		f.execs[e.ID] = e
		f.emit("exec_create", c)
		reply(w, 201, map[string]string{"Id": e.ID})
	default:
		refuse(w, 404, "page not found")
	}
}

// wait sends the head at once, and the body when the condition holds.
func (f *fakeDocker) wait(w http.ResponseWriter, r *http.Request, ref string) {
	condition := r.URL.Query().Get("condition")
	f.mu.Lock()
	c := f.find(ref)
	if c == nil {
		f.mu.Unlock()
		refuse(w, 404, "No such container: "+ref)
		return
	}
	exits := c.exits
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	http.NewResponseController(w).Flush()
	for {
		f.mu.Lock()
		over := false
		switch condition {
		case "next-exit":
			over = c.exits > exits
		case "removed":
			over = f.containers[c.ID] != c
		default:
			over = !holding(c.Status)
		}
		changed, code := f.changed, c.ExitCode
		f.mu.Unlock()
		if over {
			json.NewEncoder(w).Encode(map[string]int{"StatusCode": code})
			return
		}
		select {
		case <-changed:
		case <-r.Context().Done():
			return
		}
	}
}

func (f *fakeDocker) execRoute(w http.ResponseWriter, r *http.Request, id, action string, body []byte) {
	f.mu.Lock()
	e := f.execs[id]
	f.mu.Unlock()
	switch {
	case e == nil:
		refuse(w, 404, "No such exec instance: "+id)
	case r.Method == "GET" && action == "json":
		reply(w, 200, map[string]any{"ID": e.ID, "ContainerID": e.Container, "Running": false, "ExitCode": 0})
	case r.Method == "POST" && action == "resize":
		w.WriteHeader(200)
	case r.Method == "POST" && action == "start":
		var in struct{ Detach bool }
		json.Unmarshal(body, &in)
		if in.Detach {
			w.WriteHeader(200)
			return
		}
		f.attach(w, r, "exec", e.Container)
	default:
		refuse(w, 404, "page not found")
	}
}

func (f *fakeDocker) attach(w http.ResponseWriter, r *http.Request, kind, container string) {
	conn, brw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		f.t.Error(err)
		return
	}
	f.mu.Lock()
	f.hijacked[conn] = true
	stream := f.Stream
	f.mu.Unlock()
	defer func() {
		conn.Close()
		f.mu.Lock()
		delete(f.hijacked, conn)
		f.mu.Unlock()
	}()
	head := "HTTP/1.1 200 OK\r\n"
	if r.Header.Get("Upgrade") != "" {
		head = "HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n"
	}
	io.WriteString(conn, head+"Content-Type: application/vnd.docker.raw-stream\r\n\r\n")
	var in *bufio.Reader = brw.Reader // holds what came with the request
	stream(&fakeStream{Kind: kind, Container: container, In: in, Out: conn, conn: conn})
}

func (f *fakeDocker) thingsRoute(w http.ResponseWriter, r *http.Request, parts []string, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	list, networks := &f.volumes, parts[0] == "networks"
	if networks {
		list = &f.networks
	}
	show := func(n *fakeNetwork) map[string]any {
		if networks {
			return map[string]any{"Id": n.ID, "Name": n.Name, "Labels": n.Labels}
		}
		return map[string]any{"Name": n.Name, "Labels": n.Labels}
	}
	at := func(ref string) int {
		return slices.IndexFunc(*list, func(n *fakeNetwork) bool { return n.ID == ref || n.Name == ref })
	}
	switch {
	case r.Method == "POST" && len(parts) == 2 && parts[1] == "create":
		n := &fakeNetwork{}
		if err := json.Unmarshal(body, n); err != nil {
			refuse(w, 400, err.Error())
			return
		}
		n.ID = fakeID()
		if n.Name == "" {
			n.Name = n.ID
		}
		*list = append(*list, n)
		reply(w, 201, show(n))
	case r.Method == "GET" && len(parts) == 1:
		filters := parseFilters(r.URL.Query())
		out := []map[string]any{}
		for _, n := range *list {
			if matchLabels(filters["label"], n.Labels) {
				out = append(out, show(n))
			}
		}
		if networks {
			reply(w, 200, out)
		} else {
			reply(w, 200, map[string]any{"Volumes": out})
		}
	case len(parts) == 2 && at(parts[1]) < 0:
		refuse(w, 404, "no such "+strings.TrimSuffix(parts[0], "s")+": "+parts[1])
	case r.Method == "GET" && len(parts) == 2:
		reply(w, 200, show((*list)[at(parts[1])]))
	case r.Method == "DELETE" && len(parts) == 2:
		i := at(parts[1])
		*list = slices.Delete(*list, i, i+1)
		w.WriteHeader(204)
	default:
		refuse(w, 404, "page not found")
	}
}

// ---- the limiter

type fakeLimiter struct {
	mu     sync.Mutex
	use    int // what UseMB answers
	useErr error
	setErr error        // SetAgentMB fails: the call is recorded, the limit stays
	onSet  func(mb int) // called for every SetAgentMB, before it returns
	sets   []int
	agent  int
}

func (l *fakeLimiter) SetAgentMB(mb int) error {
	l.mu.Lock()
	l.sets = append(l.sets, mb)
	err, on := l.setErr, l.onSet
	if err == nil {
		l.agent = mb
	}
	l.mu.Unlock()
	if on != nil {
		on(mb)
	}
	return err
}

func (l *fakeLimiter) UseMB() (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.use, l.useErr
}

// change alters use, useErr, setErr or onSet while the gate runs.
func (l *fakeLimiter) change(fn func(*fakeLimiter)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fn(l)
}

func (l *fakeLimiter) calls() []int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.sets)
}

// agentMB is the limit that was last set with success.
func (l *fakeLimiter) agentMB() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.agent
}
