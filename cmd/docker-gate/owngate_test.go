package main

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

// gates is a hidden folder with the folders of two gates: the judging one's own
// and another's. root holds the hidden folder and is the same on both sides, so
// all of it can be named by its path outside too.
type gates struct{ root, hidden, own, other string }

func newGates(t *testing.T, h *testGate, c closedView) gates {
	t.Helper()
	root := shortDir(t)
	g := gates{root: root, hidden: root + "/h", own: root + "/h/m", other: root + "/h/o"}
	for _, d := range []string{g.own, g.other} {
		if err := os.MkdirAll(d+"/a", 0o700); err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{d + "/a/d", d + "/c"} {
			l, err := net.Listen("unix", s)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { l.Close() })
		}
	}
	h.g.Own = g.own + "/a/d"
	h.g.View.Maps[2] = Mapping{"/run/optio-docker/a", g.own + "/a"}
	h.g.View.Same = append(h.g.View.Same, root)
	h.g.View.Hide = []string{g.hidden}
	return g
}

func TestTheOwnSocketAndItsFolderAreMountedFromAHiddenFolder(t *testing.T) {
	for _, counting := range []bool{false, true} {
		h, c := viewGate(t, counting)
		g := newGates(t, h, c)
		socket, folder := g.own+"/a/d", g.own+"/a"
		link(t, "/run/optio-docker/a/d", filepath.Join(c.work, "to-socket"))
		link(t, "/run/optio-docker/a", filepath.Join(c.work, "to-folder"))
		for p, want := range map[string]string{
			"/run/optio-docker/a/d":      socket,
			"/run/optio-docker/a":        folder,
			"/run/optio-docker//a/./d":   socket,
			"/run/optio-docker/a/x/../d": socket,
			"/run/optio-docker/a/":       folder,
			c.work + "/to-socket":        socket,
			c.work + "/to-folder":        folder,
			c.work + "/to-folder/d":      socket,
			socket:                       socket,
			folder:                       folder,
		} {
			h.judged(p, want)
		}
	}
}

func TestNothingElseBelowTheHiddenFolderIsMountedBecauseOfTheOwnSocket(t *testing.T) {
	for _, counting := range []bool{false, true} {
		h, c := viewGate(t, counting)
		g := newGates(t, h, c)
		w := c.work
		link(t, g.other+"/a/d", filepath.Join(w, "to-other"))
		link(t, g.other+"/a", filepath.Join(w, "to-others"))
		link(t, g.own, filepath.Join(w, "to-mine"))
		link(t, "/run/optio-docker/a", filepath.Join(w, "to-folder"))
		for _, p := range []string{
			g.other + "/a/d", g.other + "/a", g.other, g.other + "/c",
			g.own + "/c", g.own + "/a/x", g.own + "/a/d/x", g.own + "/ax",
			g.own + "/a/../../o/a/d", g.hidden + "//o/a/d",
			w + "/to-other", w + "/to-others", w + "/to-others/d", w + "/to-mine/c",
			g.hidden + "/x", g.own, g.hidden, g.own + "/a/..", w + "/to-mine",
		} {
			h.judged(p, closed(p))
		}
		h.judged(g.root, holds(g.root, g.hidden))
		// no name of the view's own folder leads above it
		for _, p := range []string{"/run/optio-docker/a/..", "/run/optio-docker/a/../o/a/d"} {
			h.judged(p, c.refusal(p))
		}
	}
}

// Only what lies above the gate's folder stops counting for it: a path that is
// hidden by its own name, or lies in the folder, stays hidden.
func TestWhatIsHiddenInTheOwnFolderStaysHidden(t *testing.T) {
	h, c := viewGate(t, true)
	g := newGates(t, h, c)
	const socket, folder = "/run/optio-docker/a/d", "/run/optio-docker/a"
	h.g.View.Hide = []string{g.hidden, g.own + "/a/key"}
	h.judged(socket, g.own+"/a/d")
	h.judged(folder, holds(folder, g.own+"/a/key"))
	h.judged(folder+"/key", closed(folder+"/key"))
	h.g.View.Hide = []string{g.hidden, g.own + "/a/d"}
	h.judged(socket, closed(socket))
	h.judged(folder, holds(folder, g.own+"/a/d"))
	h.g.View.Hide = []string{g.hidden, g.own + "/a"}
	h.judged(socket, closed(socket))
	h.judged(folder, closed(folder))
}

// The gate's folder is known by the place the gate listens at: a link that
// stands there later does not move the exception to what it leads to.
func TestALinkInPlaceOfTheOwnSocketOrFolderOpensNothingElse(t *testing.T) {
	for _, what := range []string{"/a/d", "/a"} {
		h, c := viewGate(t, true)
		g := newGates(t, h, c)
		if err := os.RemoveAll(g.own + what); err != nil {
			t.Fatal(err)
		}
		link(t, g.other+what, g.own+what)
		h.judged(g.other+what, closed(g.other+what))
		h.judged(g.other+"/a/d", closed(g.other+"/a/d"))
		h.judged("/run/optio-docker/a/d", closed("/run/optio-docker/a/d"))
	}
}

// Where the gate listens through a link, Docker gets the gate's own name for it.
func TestTheOwnSocketIsFoundThroughALinkOutside(t *testing.T) {
	h, c := viewGate(t, true)
	g := newGates(t, h, c)
	through := g.root + "/l"
	link(t, g.hidden, through)
	h.g.Own = through + "/m/a/d"
	h.g.View.Hide = []string{through}
	h.judged("/run/optio-docker/a/d", through+"/m/a/d")
	h.judged("/run/optio-docker/a", through+"/m/a")
	h.judged(g.other+"/a/d", closed(g.other+"/a/d"))
}
