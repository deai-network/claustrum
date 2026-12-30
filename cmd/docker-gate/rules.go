// rules.go: what is changed and what is refused.
//
// Where the gate has a view of the machine (paths.go), the paths that Docker is
// to mount are resolved in it too.
//
// Docker reads field names without regard to case, and of two such fields it
// takes the later one, or merges them. So an object that is judged must not have
// two names that are equal under that rule, and every field that is read is
// found by that rule and written back under Docker's own name.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// bodyLimit is the most of a judged body that is read.
const bodyLimit = 16 << 20

// object is one JSON object, its values as they came.
type object map[string]json.RawMessage

func unreadable(why string) error {
	return &Refusal{Code: "unreadable", Text: "optio: the request can't be read, so it is not passed on: " + why}
}

// parseObject reads data as one object and nothing after it.
func parseObject(data []byte) (object, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, unreadable("no JSON object")
	}
	o := object{}
	var names []string
	for d.More() {
		t, err := d.Token()
		name, ok := t.(string)
		if err != nil || !ok {
			return nil, unreadable("broken JSON")
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil, unreadable("broken JSON")
		}
		o[name] = v
		names = append(names, name)
	}
	if _, err := d.Token(); err != nil {
		return nil, unreadable("broken JSON")
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, unreadable("something follows the JSON object")
	}
	// Docker's rule is EqualFold's. A body has few names, but it may be made to
	// have many: fold each once.
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		f := fold(name)
		if seen[f] {
			return nil, unreadable("the field " + strconv.Quote(name) + " is there twice")
		}
		seen[f] = true
	}
	return o, nil
}

// fold gives the same text for all that are equal under strings.EqualFold.
func fold(s string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return least
	}, s)
}

// take removes the field Docker would read as name; nil when there is none or
// it is null.
func (o object) take(name string) json.RawMessage {
	for k, v := range o {
		if strings.EqualFold(k, name) {
			delete(o, k)
			if string(v) == "null" {
				return nil
			}
			return v
		}
	}
	return nil
}

// number takes a byte count: 0 when it isn't named.
func (o object) number(name string) (int64, error) {
	v := o.take(name)
	var n int64
	if v != nil && (json.Unmarshal(v, &n) != nil || n < -1) {
		return 0, unreadable(name + " is no size")
	}
	return n, nil
}

// size is number for a limit, which can't be below 0.
func (o object) size(name string) (int64, error) {
	n, err := o.number(name)
	if err == nil && n < 0 {
		err = unreadable(name + " is no size")
	}
	return n, err
}

// child takes the object under name; empty when there is none.
func (o object) child(name string) (object, error) {
	v := o.take(name)
	if v == nil {
		return object{}, nil
	}
	return parseObject(v)
}

func (o object) set(name string, v any) {
	o.take(name)
	o[name] = encode(v)
}

// encode writes without changing any text ("<" stays "<").
func encode(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return []byte("null") // only texts, numbers and parsed values come here
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

func readBody(r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, bodyLimit+1))
	if err != nil {
		return nil, unreadable("it did not arrive whole")
	}
	if len(b) > bodyLimit {
		return nil, unreadable("it is longer than 16 MB")
	}
	return b, nil
}

func readObject(r *http.Request) (object, []byte, error) {
	b, err := readBody(r)
	if err != nil {
		return nil, nil, err
	}
	o, err := parseObject(b)
	return o, b, err
}

// withBody is what Docker gets: these bytes, with their length.
func (g *Gate) withBody(ctx context.Context, r *http.Request, body []byte) *http.Request {
	out := g.outgoing(ctx, r)
	out.ContentLength = int64(len(body))
	out.TransferEncoding = nil
	out.Body = nil
	if len(body) > 0 {
		out.Body = io.NopCloser(bytes.NewReader(body))
	}
	return out
}

func (g *Gate) send(w http.ResponseWriter, r *http.Request, body []byte) {
	resp, err := g.roundTrip(g.withBody(r.Context(), r, body))
	if err != nil {
		fail(w, err)
		return
	}
	relay(w, resp)
}

// label puts the task's label among o's.
func (g *Gate) label(o object) error {
	labels, err := o.labels()
	if err != nil {
		return err
	}
	labels[taskLabel] = encode(g.Label)
	for name := range labels {
		if name == builderLabel {
			delete(labels, name)
		}
	}
	o.set("Labels", labels)
	return nil
}

// labels: their names are the user's, and Docker reads them as they are.
func (o object) labels() (object, error) {
	labels := object{}
	if v := o.take("Labels"); v != nil && json.Unmarshal(v, &labels) != nil {
		return nil, unreadable("Labels is no object")
	}
	return labels, nil
}

// POST /containers/create
func (g *Gate) create(w http.ResponseWriter, r *http.Request) {
	judge := g.judgeCreate
	if g.Ledger == nil {
		judge = g.judgeCounted
	}
	body, err := judge(r)
	if err != nil {
		fail(w, err)
		return
	}
	g.send(w, r, body)
}

func (g *Gate) judgeCreate(r *http.Request) ([]byte, error) {
	top, _, err := readObject(r)
	if err != nil {
		return nil, err
	}
	host, err := top.child("HostConfig")
	if err != nil {
		return nil, err
	}
	// Older Docker reads memory at the top of the body where HostConfig names none.
	topMemory, err := top.size("Memory")
	if err != nil {
		return nil, err
	}
	top.take("MemorySwap")
	memory, err := host.size("Memory")
	if err != nil {
		return nil, err
	}
	reservation, err := host.size("MemoryReservation")
	if err != nil {
		return nil, err
	}
	if reservation > 0 {
		host.set("MemoryReservation", reservation)
	}
	if memory == 0 {
		memory = topMemory
	}
	if memory == 0 {
		memory = int64(g.Ledger.DefaultMB(megabytes(reservation))) << 20
	}
	if err := g.Ledger.CanEverFit(megabytes(memory)); err != nil {
		return nil, err
	}
	host.set("Memory", memory)
	host.set("MemorySwap", memory)
	if err := g.mounts(top, host); err != nil {
		return nil, err
	}
	top.set("HostConfig", host)
	if err := g.label(top); err != nil {
		return nil, err
	}
	// buildx names the container in the request's query
	if r.URL.Query().Get("name") == builderContainer(g.Label) {
		labels, err := top.labels()
		if err != nil {
			return nil, err
		}
		labels[builderLabel] = encode(g.Label)
		top.set("Labels", labels)
	}
	return encode(top), nil
}

// judgeCounted is judgeCreate without a budget: what the client says of memory
// stays as it is.
func (g *Gate) judgeCounted(r *http.Request) ([]byte, error) {
	top, _, err := readObject(r)
	if err != nil {
		return nil, err
	}
	host, err := top.child("HostConfig")
	if err == nil {
		err = g.mounts(top, host)
	}
	if err == nil {
		if len(host) > 0 {
			top.set("HostConfig", host)
		}
		err = g.label(top)
	}
	if err != nil {
		return nil, err
	}
	return encode(top), nil
}

// mounts judges what a create names to be mounted. Older Docker takes the host's
// settings from the top of the body where it has no HostConfig, so with a view
// that is judged too.
func (g *Gate) mounts(top, host object) error {
	if err := g.sources(host); err != nil {
		return err
	}
	if g.View == nil {
		return nil
	}
	return g.sources(top)
}

// into has judge look at the object under name, if there is one.
func (o object) into(name string, judge func(object) error) error {
	v := o.take(name)
	if v == nil {
		return nil
	}
	child, err := parseObject(v)
	if err == nil {
		err = judge(child)
	}
	if err != nil {
		return err
	}
	o.set(name, child)
	return nil
}

// text is the field under name, which stays; "" without one.
func (o object) text(name string) (string, error) {
	v := o.take(name)
	if v == nil {
		return "", nil
	}
	var s string
	if json.Unmarshal(v, &s) != nil {
		return "", unreadable(name + " is no text")
	}
	o.set(name, s)
	return s, nil
}

// device resolves the folder that a volume of Docker's own driver binds, the
// only one of its kinds that takes a path of the machine. The names of the
// options are read as they are, as the driver reads them.
func (g *Gate) device(o object, driverField, optionsField string) error {
	driver, err := o.text(driverField)
	if err != nil || driver != "" && driver != "local" {
		return err
	}
	v := o.take(optionsField)
	if v == nil {
		return nil
	}
	var options map[string]string
	if json.Unmarshal(v, &options) != nil {
		return unreadable(optionsField + " is no object of texts")
	}
	binds := slices.ContainsFunc(strings.Split(options["o"], ","), func(word string) bool {
		word = strings.TrimSpace(word)
		return word == "bind" || word == "rbind"
	})
	if device := options["device"]; binds && device != "" {
		if options["device"], err = g.resolve(device); err != nil {
			return err
		}
	}
	o.set(optionsField, options)
	return nil
}

// resolve is what Docker gets for a source in a view. Docker's own socket,
// however the view leads there, is replaced by the gate's, and what holds it is
// refused as a hidden path is. The gate's own socket and its folder can be
// mounted although they are hidden.
func (g *Gate) resolve(source string) (string, error) {
	outside, err := g.View.resolveFor(source, g.Own)
	if err != nil {
		return "", err
	}
	real, upstream := followed(outside), followed(g.Upstream)
	switch {
	case real == upstream:
		return g.Own, nil
	case below(upstream, real):
		return "", refuseHolding(source, g.Upstream)
	}
	return outside, nil
}

// sources puts the gate's socket where a bind or mount names Docker's real one,
// and with a view resolves every other absolute path that is to be mounted.
// What names no path of the machine passes: a named volume, an image, a tmpfs,
// a source that is not absolute (Docker takes it in Binds for a volume's name,
// and refuses it for a mount of type bind).
func (g *Gate) sources(host object) error {
	real, realErr := os.Stat(g.Upstream)
	isReal := func(source string) bool {
		if realErr != nil || !filepath.IsAbs(source) {
			return false
		}
		// as Docker cleans it before it mounts: "s/", "s/." and "x/../s" are s
		s, err := os.Stat(filepath.Clean(source))
		return err == nil && os.SameFile(s, real)
	}
	if v := host.take("Binds"); v != nil {
		var binds []string
		if json.Unmarshal(v, &binds) != nil {
			return unreadable("Binds is no list of texts")
		}
		for i, b := range binds {
			source, rest, ok := strings.Cut(b, ":")
			switch {
			case !ok:
			case isReal(source):
				binds[i] = g.Own + ":" + rest
			case g.View != nil && filepath.IsAbs(source):
				outside, err := g.resolve(source)
				if err != nil {
					return err
				}
				// Docker would take what follows a ":" for the target
				if strings.Contains(outside, ":") {
					return g.View.refusal(source)
				}
				binds[i] = outside + ":" + rest
			}
		}
		host.set("Binds", binds)
	}
	if v := host.take("Mounts"); v != nil {
		var list []json.RawMessage
		if json.Unmarshal(v, &list) != nil {
			return unreadable("Mounts is no list")
		}
		for i, one := range list {
			m, err := parseObject(one)
			if err != nil {
				return err
			}
			var source string
			if s := m.take("Source"); s != nil {
				if json.Unmarshal(s, &source) != nil {
					return unreadable("a mount's Source is no text")
				}
				kind := ""
				if g.View != nil {
					if kind, err = m.text("Type"); err != nil {
						return err
					}
				}
				switch {
				case isReal(source):
					source = g.Own
				case g.View != nil && kind == "bind" && filepath.IsAbs(source):
					if source, err = g.resolve(source); err != nil {
						return err
					}
				}
				m.set("Source", source)
			}
			if g.View != nil {
				err = m.into("VolumeOptions", func(volume object) error {
					return volume.into("DriverConfig", func(driver object) error {
						return g.device(driver, "Name", "Options")
					})
				})
				if err != nil {
					return err
				}
			}
			list[i] = encode(m)
		}
		host.set("Mounts", list)
	}
	return nil
}

// POST /networks/create, /volumes/create
func (g *Gate) createLabelled(w http.ResponseWriter, r *http.Request) {
	top, _, err := readObject(r)
	if err == nil && g.View != nil && strings.HasSuffix(r.URL.Path, "/volumes/create") {
		err = g.device(top, "Driver", "DriverOpts")
	}
	if err == nil {
		err = g.label(top)
	}
	if err != nil {
		fail(w, err)
		return
	}
	g.send(w, r, encode(top))
}

// container finds what ref names. It answers the request itself when there is
// nothing to judge: Docker is away, or there is none (passing that on could
// reach one that is made meanwhile).
func (g *Gate) container(w http.ResponseWriter, r *http.Request, ref string) *Container {
	c, err := g.Docker.Inspect(r.Context(), ref)
	if err != nil {
		fail(w, err)
	} else if c == nil {
		say(w, http.StatusNotFound, "No such container: "+ref)
	}
	return c
}

// held is container, and no other request starts or resizes it until release.
func (g *Gate) held(w http.ResponseWriter, r *http.Request, ref string) (c *Container, release func()) {
	if c = g.container(w, r, ref); c == nil {
		return nil, nil
	}
	release = g.hold(c.ID)
	if c = g.container(w, r, c.ID); c == nil {
		release()
		return nil, nil
	}
	return c, release
}

func (g *Gate) ours(c *Container) bool { return c.Labels[taskLabel] == g.Label }

// holdsShare says whether a container with this status holds its share.
func holdsShare(status string) bool {
	return status == "running" || status == "restarting" || status == "paused"
}

func notOurs(c *Container) string {
	return "optio: the container " + c.Name + " was not made by this task, so it can't be started or given other limits here"
}

// byID is r for the container's full id: a name can change hands meanwhile.
func byID(r *http.Request, version, id, verb string) *http.Request {
	out := r.Clone(r.Context())
	out.URL.Path = version + "/containers/" + id + "/" + verb
	return out
}

// claimed passes a request on between Begin and Done, then looks.
func (g *Gate) claimed(w http.ResponseWriter, r *http.Request, body []byte, c *Container, share *Claim) {
	// Docker goes on when the agent's client goes; so does the claim
	ctx := context.WithoutCancel(r.Context())
	resp, err := g.roundTrip(g.withBody(ctx, r, body))
	share.Done(err == nil && resp.StatusCode < 400)
	g.lookAt(ctx, c.ID)
	if err != nil {
		fail(w, err)
		return
	}
	relay(w, resp)
}

// POST /containers/{id}/start, /restart, /unpause
//
// A gate that only counts starts any container, one that the task did not make
// too, since one made before the gate or by the user would otherwise no longer
// start; such a one is in no list of the task.
func (g *Gate) start(w http.ResponseWriter, r *http.Request, version, ref, verb string) {
	// Docker before API 1.24 takes new host settings from the body of a start.
	// The longest that says nothing is "null\r\n"; none of it is passed on.
	b, err := io.ReadAll(io.LimitReader(r.Body, 8))
	if err != nil || len(b) > 7 {
		refuse403(w, "optio: a "+verb+" with a body is not passed on")
		return
	}
	if g.Ledger == nil {
		g.send(w, r, nil)
		return
	}
	c, release := g.held(w, r, ref)
	if c == nil {
		return
	}
	defer release()
	r = byID(r, version, c.ID, verb)
	if !g.ours(c) {
		if verb == "restart" && holdsShare(c.Status) {
			g.send(w, r, nil)
			return
		}
		refuse403(w, notOurs(c))
		return
	}
	share, err := g.Ledger.Begin(c.ID, c.Name, c.MemoryMB)
	if err != nil {
		// Docker removes a --rm container whose start fails; without that
		// `docker run --rm` waits for ever
		if verb == "start" && c.AutoRemove && c.NeverStarted {
			g.Docker.Remove(context.WithoutCancel(r.Context()), c.ID)
		}
		fail(w, err)
		return
	}
	g.claimed(w, r, nil, c, share)
}

// POST /containers/{id}/update
func (g *Gate) update(w http.ResponseWriter, r *http.Request, version, ref string) {
	if g.Ledger == nil {
		g.pass(w, r)
		return
	}
	top, raw, err := readObject(r)
	if err != nil {
		fail(w, err)
		return
	}
	memory, err := top.size("Memory")
	var swap, reservation int64
	if err == nil {
		swap, err = top.number("MemorySwap")
	}
	if err == nil {
		reservation, err = top.size("MemoryReservation")
	}
	if err != nil {
		fail(w, err)
		return
	}
	c, release := g.held(w, r, ref)
	if c == nil {
		return
	}
	defer release()
	r = byID(r, version, c.ID, "update")
	named := memory != 0 || swap != 0 || reservation != 0
	if !g.ours(c) {
		if named {
			refuse403(w, notOurs(c))
			return
		}
		g.send(w, r, raw)
		return
	}
	if memory == 0 && swap == 0 {
		g.send(w, r, raw)
		return
	}
	resize := memory != 0
	if !resize { // the swap alone: it stays at the limit
		memory = int64(c.MemoryMB) << 20
	}
	if reservation != 0 {
		top.set("MemoryReservation", reservation)
	}
	top.set("Memory", memory)
	top.set("MemorySwap", memory)
	body := encode(top)
	if !resize {
		g.send(w, r, body)
		return
	}
	if !holdsShare(c.Status) {
		if err := g.Ledger.CanEverFit(megabytes(memory)); err != nil {
			fail(w, err)
			return
		}
		g.send(w, r, body)
		return
	}
	share, err := g.Ledger.Begin(c.ID, c.Name, megabytes(memory))
	if err != nil {
		fail(w, err)
		return
	}
	g.claimed(w, r, body, c, share)
}
