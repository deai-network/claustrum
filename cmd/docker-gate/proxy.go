// proxy.go: what the agent's requests meet.
//
// Every request is judged on its decoded path, which has to be in its plain
// form, and reaches Docker as that path encoded anew: Docker reads what was
// judged. Only the bodies of the judged rows are read (rules.go); all else is
// streamed. A request that can become a raw stream goes its own way (tunnel.go).

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
)

// Gate is one task's gate. It is not to be copied.
type Gate struct {
	Ledger   *Ledger // nil: the gate only counts
	Docker   Docker
	Label    string // the value of the label optio.task
	Upstream string // Docker's real socket
	Own      string // the gate's own socket, D/a/d
	Builds   string // "refuse" or "count-not"; without a Ledger, builds pass
	Notes    *Notes
	View     *View

	ooms    map[string]*oomSeen                  // by container id; the watcher's only (oom.go)
	looking sync.Mutex                           // one Look at a time (watch.go)
	look    func(ctx context.Context, id string) // nil: Look; a test's own

	// one request at a time that starts or resizes a container, by its id
	busyMu     sync.Mutex
	busy       map[string]*busy
	buildNoted atomic.Bool
}

type busy struct {
	sync.Mutex
	waiting int
}

func (g *Gate) lookAt(ctx context.Context, id string) {
	if g.look != nil {
		g.look(ctx, id)
		return
	}
	g.Look(ctx, id)
}

// hold waits until no other request holds id.
func (g *Gate) hold(id string) (release func()) {
	g.busyMu.Lock()
	if g.busy == nil {
		g.busy = map[string]*busy{}
	}
	b := g.busy[id]
	if b == nil {
		b = &busy{}
		g.busy[id] = b
	}
	b.waiting++
	g.busyMu.Unlock()
	b.Lock()
	return func() {
		b.Unlock()
		g.busyMu.Lock()
		defer g.busyMu.Unlock()
		if b.waiting--; b.waiting == 0 {
			delete(g.busy, id)
		}
	}
}

var (
	// as Docker's router has it
	apiVersion = regexp.MustCompile(`^/v[0-9.]+/`)
	// a name may hold "/" (links)
	startPath  = regexp.MustCompile(`^/containers/(.+)/(start|restart|unpause)$`)
	updatePath = regexp.MustCompile(`^/containers/(.+)/update$`)
	attachPath = regexp.MustCompile(`^/containers/.+/attach(/ws)?$`)
	execStart  = regexp.MustCompile(`^/exec/.+/start$`)
)

// splitVersion cuts "/v1.45" off; version is "" without one.
func splitVersion(p string) (version, rest string) {
	if v := apiVersion.FindString(p); v != "" {
		return v[:len(v)-1], p[len(v)-1:]
	}
	return "", p
}

func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	full := r.URL.Path
	if r.Method == http.MethodConnect || !strings.HasPrefix(full, "/") || path.Clean(full) != full {
		refuse403(w, "optio: this request's path is not in its plain form, so it is not passed on")
		return
	}
	version, p := splitVersion(full)

	if r.Method == http.MethodPost {
		switch {
		case p == "/containers/create":
			g.create(w, r)
			return
		case p == "/networks/create" || p == "/volumes/create":
			g.createLabelled(w, r)
			return
		case startPath.MatchString(p):
			m := startPath.FindStringSubmatch(p)
			g.start(w, r, version, m[1], m[2])
			return
		case updatePath.MatchString(p):
			g.update(w, r, version, updatePath.FindStringSubmatch(p)[1])
			return
		case (p == "/build" || p == "/session" || p == "/grpc") && g.Ledger != nil:
			if g.Builds != "count-not" {
				refuse403(w, "optio: Docker's own builder can't be limited, so it can't be used in this task. "+
					"Where the task has an image builder of its own, `docker build` works with it: leave "+
					"DOCKER_BUILDKIT and BUILDX_BUILDER as they are. A task has none without the buildx plugin, "+
					"or where the operator has switched it off (OPTIO_DOCKER_BUILDER_IMAGE).")
				return
			}
			if g.buildNoted.CompareAndSwap(false, true) {
				g.Notes.Add("build-uncounted", "", 0)
			}
		case under(p, "/services") || p == "/swarm/init" || p == "/swarm/join":
			g.refuseUncounted(w, "optio: swarm services can't be used in this task: their containers' memory can't be counted",
				"optio: swarm services can't be used in this task: what they run can't be tracked")
			return
		case under(p, "/plugins"):
			g.refuseUncounted(w, "optio: Docker plugins can't be installed or changed in this task: their memory can't be counted",
				"optio: Docker plugins can't be installed or changed in this task: what they run can't be tracked")
			return
		}
	}

	// Only these routes are upgraded: Docker can speak HTTP/2 over an upgrade,
	// and through such a tunnel nothing would be judged.
	stream := attachPath.MatchString(p) || r.Method == http.MethodPost && execStart.MatchString(p)
	switch {
	case stream || r.Method == http.MethodPost && (p == "/session" || p == "/grpc") && r.Header.Get("Upgrade") != "":
		g.tunnel(w, r)
	default:
		g.pass(w, r)
	}
}

// refuseUncounted refuses what a gate can't follow: budget is the text of one
// with a budget, counting that of one without.
func (g *Gate) refuseUncounted(w http.ResponseWriter, budget, counting string) {
	if g.Ledger == nil {
		refuse403(w, counting)
		return
	}
	refuse403(w, budget)
}

func under(p, root string) bool { return p == root || strings.HasPrefix(p, root+"/") }

func say(w http.ResponseWriter, status int, message string) {
	b, _ := json.Marshal(map[string]string{"message": message})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(append(b, '\n'))
}

func refuse403(w http.ResponseWriter, message string) { say(w, http.StatusForbidden, message) }

// fail says why something was not done: a refusal, or Docker is away.
func fail(w http.ResponseWriter, err error) {
	var r *Refusal
	if errors.As(err, &r) {
		refuse403(w, r.Text)
		return
	}
	say(w, http.StatusBadGateway, "optio: Docker can't be reached through the task's gate: "+err.Error())
}

var hopHeaders = []string{"Connection", "Keep-Alive", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Http2-Settings", "Expect"}

// outgoing is r as Docker gets it.
func (g *Gate) outgoing(ctx context.Context, r *http.Request) *http.Request {
	out := r.Clone(ctx)
	out.RequestURI = ""
	out.URL = &url.URL{Scheme: "http", Host: "docker", Path: r.URL.Path, RawQuery: r.URL.RawQuery}
	out.Host = "docker"
	out.Close = false
	out.Trailer = nil
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	if _, ok := out.Header["User-Agent"]; !ok {
		out.Header.Set("User-Agent", "")
	}
	if r.ContentLength == 0 {
		out.Body = nil
	}
	return out
}

func (g *Gate) roundTrip(req *http.Request) (*http.Response, error) {
	t := &http.Transport{DisableKeepAlives: true, DisableCompression: true, DialContext: dialUnix(g.Upstream)}
	return t.RoundTrip(req)
}

// pass streams the request to Docker and Docker's answer back.
func (g *Gate) pass(w http.ResponseWriter, r *http.Request) {
	// Docker may answer while the upload still runs
	http.NewResponseController(w).EnableFullDuplex()
	resp, err := g.roundTrip(g.outgoing(r.Context(), r))
	if err != nil {
		fail(w, err)
		return
	}
	relay(w, resp)
}

// relay writes Docker's answer: the head at once, then every piece as it comes.
func relay(w http.ResponseWriter, resp *http.Response) {
	defer resp.Body.Close()
	h := w.Header()
	for k, v := range resp.Header {
		h[k] = v
	}
	for _, k := range hopHeaders {
		h.Del(k)
	}
	if resp.Header.Get("Content-Type") == "" {
		h["Content-Type"] = nil // none is invented
	}
	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	rc.Flush()
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			rc.Flush()
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			// a cut answer must not look like a whole one
			panic(http.ErrAbortHandler)
		}
	}
}
