package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func whole(p, inside string) string {
	return "optio: " + p + " can't be mounted as a whole: in it " + inside + " is another folder for you than for Docker. " +
		"Mount the folders in it one by one."
}

func holds(p, hidden string) string {
	return "optio: " + p + " can't be mounted: it holds " + hidden + ", which isn't open to you here."
}

func closed(p string) string { return "optio: " + p + " can't be mounted: it isn't open to you here." }

// judged posts each source in each of the three ways and compares: want is what
// Docker gets, or, beginning with "optio: ", the refusal.
func (h *testGate) judged(source, want string) {
	h.t.Helper()
	for _, b := range bodies {
		seen, before := len(h.f.requestsTo("POST", b.path)), len(h.changes())
		a := h.do("POST", b.path, b.body(source))
		if len(want) > 7 && want[:7] == "optio: " {
			var m struct{ Message string }
			json.Unmarshal([]byte(a.body), &m)
			if a.status != 403 || m.Message != want || len(h.changes()) != before {
				h.t.Errorf("%s %s: want %q, got %d %s", b.name, source, want, a.status, a.body)
			}
			continue
		}
		if a.status != 201 {
			h.t.Errorf("%s %s: %d %s", b.name, source, a.status, a.body)
			continue
		}
		var m map[string]any
		json.Unmarshal(h.f.requestsTo("POST", b.path)[seen].Body, &m)
		if got := b.source(m); got != want {
			h.t.Errorf("%s %s: %q, want %q", b.name, source, got, want)
		}
	}
}

// machine makes folders below the working folder, which has one path on both
// sides.
func machine(t *testing.T, c closedView, folders ...string) {
	t.Helper()
	for _, f := range folders {
		if err := os.MkdirAll(filepath.Join(c.work, f), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAFolderWithAnotherFolderInItIsNotMountedAsAWhole(t *testing.T) {
	for _, counting := range []bool{false, true} {
		h, c := viewGate(t, counting)
		w := c.work
		machine(t, c, "var/tmp", "run/deeper/a", "same/inside", "l")
		h.g.View.Maps = append(h.g.View.Maps,
			Mapping{w + "/var/tmp", c.short}, Mapping{w + "/run/deeper/a", c.gate}, Mapping{w + "/same/inside", w + "/same/inside"})
		link(t, w+"/var", filepath.Join(w, "l", "to-var"))
		link(t, w+"/var", filepath.Join(c.short, "to-var"))
		h.judged(w+"/var", whole(w+"/var", w+"/var/tmp"))
		h.judged(w+"/run", whole(w+"/run", w+"/run/deeper/a"))
		h.judged(w+"/run/deeper", whole(w+"/run/deeper", w+"/run/deeper/a"))
		// by the path at the end of the walk
		h.judged(w+"/l/to-var", whole(w+"/l/to-var", w+"/var/tmp"))
		h.judged("/tmp/to-var", whole("/tmp/to-var", w+"/var/tmp"))
		// the folder itself, and one that holds what is the same on both sides
		h.judged(w+"/var/tmp", c.short)
		h.judged(w+"/same", w+"/same")
	}
}

func TestWhatIsHiddenIsNotMounted(t *testing.T) {
	for _, counting := range []bool{false, true} {
		h, c := viewGate(t, counting)
		w := c.work
		machine(t, c, "home/.ssh", "home/docs", "data/keys", "other")
		os.WriteFile(filepath.Join(w, "home", "token"), nil, 0o600)
		link(t, w+"/data", filepath.Join(w, "home", "to-data"))
		// a hidden path that is a link stands for what it leads to
		link(t, w+"/data/keys", filepath.Join(w, "other", "keys"))
		link(t, w+"/home/.ssh", filepath.Join(c.short, "ssh"))
		h.g.View.Hide = []string{w + "/home/.ssh", w + "/home/token", w + "/other/keys", w + "/home/later"}
		for p, want := range map[string]string{
			w + "/home/.ssh":         closed(w + "/home/.ssh"),
			w + "/home/.ssh/id":      closed(w + "/home/.ssh/id"),
			w + "/home/token":        closed(w + "/home/token"),
			"/tmp/ssh":               closed("/tmp/ssh"),
			w + "/data/keys":         closed(w + "/data/keys"),
			w + "/home/to-data/keys": closed(w + "/home/to-data/keys"),
			w + "/home/later":        closed(w + "/home/later"),
			w + "/home":              holds(w+"/home", w+"/home/.ssh"),
			w + "/data":              holds(w+"/data", w+"/other/keys"),
			w:                        holds(w, w+"/home/.ssh"),
			w + "/home/docs":         w + "/home/docs",
			w + "/home/.sshx":        w + "/home/.sshx",
			w + "/other":             w + "/other",
		} {
			h.judged(p, want)
		}
	}
}

// A folder of the view that lies behind a link outside is compared where it
// really is.
func TestHiddenPathsAreComparedWithLinksFollowedOutside(t *testing.T) {
	h, c := viewGate(t, true)
	real := filepath.Join(shortDir(t), "real")
	os.MkdirAll(filepath.Join(real, "secret"), 0o700)
	through := filepath.Join(c.work, "through")
	link(t, real, through)
	h.g.View.Maps = append(h.g.View.Maps, Mapping{"/data", through})
	h.g.View.Hide = []string{real + "/secret"}
	h.judged("/data/secret/x", closed("/data/secret/x"))
	h.judged("/data", holds("/data", real+"/secret"))
	h.judged("/data/open", through+"/open")
}

// Docker's socket counts as hidden for what holds it; the socket itself is the
// gate's, also where only a link that the agent made leads there.
func TestTheRealSocketIsNotReachedThroughAView(t *testing.T) {
	h, c := viewGate(t, false)
	folder := filepath.Dir(h.f.socket)
	h.g.View.Same = append(h.g.View.Same, folder)
	link(t, h.f.socket, filepath.Join(c.short, "sock"))
	link(t, folder, filepath.Join(c.short, "folder"))
	h.judged(folder, holds(folder, h.f.socket))
	h.judged("/tmp/folder", holds("/tmp/folder", h.f.socket))
	h.judged("/tmp/sock", h.socket)
	h.judged(folder+"/beside", folder+"/beside")
}

func TestHideFlag(t *testing.T) {
	words := []string{"start", "--record", "R", "--dir", "D", "--label", "V", "--upstream", "S", "--count-only"}
	with := func(more ...string) []string { return append(append([]string{}, words...), more...) }
	for _, argv := range [][]string{
		with("--hide", "/x"), with("--same", "/w", "--hide", "x"), with("--same", "/w", "--hide", "/x/"),
		with("--same", "/w", "--hide", ""),
	} {
		calls := spy(t, nil, nil)
		var out bytes.Buffer
		if code := run(argv, &out); code != 2 || len(*calls) != 0 {
			t.Errorf("%q: exit %d, %v", argv, code, *calls)
		}
	}
	calls := spy(t, nil, nil)
	var out bytes.Buffer
	if code := run(with("--map", "/tmp=/a", "--hide", "/h", "--hide", "/i"), &out); code != 0 {
		t.Fatal(out.String())
	}
	o := (*calls)[1].(StartOptions)
	if !reflect.DeepEqual(o.Hide, []string{"/h", "/i"}) {
		t.Errorf("%+v", o)
	}
	calls = spy(t, nil, nil)
	if run(serveArgs(o), &out); !reflect.DeepEqual((*calls)[1], o) {
		t.Errorf("%+v", (*calls)[1])
	}
}

func TestHiddenPathsAreInTheRecord(t *testing.T) {
	e := countEnv(t)
	work := shortDir(t)
	e.o.Same, e.o.Hide = []string{work}, []string{work + "/secret"}
	e.mustStart()
	for _, again := range []bool{false, true} {
		if again {
			e.o.Same, e.o.Hide, e.o.Keep = nil, nil, true
			e.mustStart()
		}
		if a := e.create(work + "/secret"); a.status != 403 {
			t.Error(again, a)
		}
		var r gateRecord
		b, _ := os.ReadFile(e.o.Record)
		json.Unmarshal(b, &r)
		if r.View == nil || !reflect.DeepEqual(r.View.Hide, []string{work + "/secret"}) {
			t.Errorf("record %s", b)
		}
	}
}

// The rule holds for every folder of the view, of either kind: what lies there
// for the agent has to be what Docker would show there.
func TestAFolderIsMountedAsAWholeOnlyIfAllInItIsTheSameForDocker(t *testing.T) {
	for _, counting := range []bool{false, true} {
		h, c := viewGate(t, counting)
		w := c.work
		machine(t, c, "tree/tmp/project", "tree/kept", "other")
		// a working folder below a folder that is another one outside
		h.g.View.Maps = append(h.g.View.Maps, Mapping{"/data", w + "/other"},
			Mapping{"/fits", w + "/tree"}, Mapping{"/fits/kept", w + "/tree/kept"})
		h.g.View.Same = append(h.g.View.Same, "/tmp/project", "/data/project")
		link(t, "/tmp", filepath.Join(w, "to-tmp"))
		h.judged("/tmp", whole("/tmp", "/tmp/project"))
		h.judged(w+"/to-tmp", whole(w+"/to-tmp", "/tmp/project"))
		h.judged("/data", whole("/data", "/data/project"))
		h.judged("/tmp/project", "/tmp/project")
		h.judged("/tmp/beside", c.short+"/beside")
		// another name outside, but the same place as the folder above gives
		h.judged("/fits", w+"/tree")
	}
}
