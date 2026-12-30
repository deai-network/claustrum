// paths.go: a gate for an agent that lives in a closed view of the machine,
// where some paths mean other folders than outside and most are not there at
// all. The gate runs outside, as Docker does, so a path that Docker is to mount
// is resolved as the agent sees it, or refused.
//
// This guards against mistakes. It is no lock: between the look and Docker's
// mount a link can change.

package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// linkLimit is the most links that are followed in one path.
const linkLimit = 40

// Mapping is one --map VIEW=HOST: what the agent sees below View lies below
// Host outside.
type Mapping struct {
	View string `json:"view"`
	Host string `json:"host"`
}

// View is what the agent sees of the machine, as far as Docker may mount it:
// the folders of Maps, and those of Same, which have the same path outside.
// Hide are files and folders of the machine, named as they are outside, that
// the view doesn't show although they lie in one of those.
type View struct {
	Maps []Mapping `json:"maps,omitempty"`
	Same []string  `json:"same,omitempty"`
	Hide []string  `json:"hide,omitempty"`
}

// below says whether path is root or lies below it; both are clean.
func below(path, root string) bool {
	return root == "/" || path == root || strings.HasPrefix(path, root+"/")
}

// root finds the longest of the view's folders that holds path, and where path
// lies outside.
func (v View) root(path string) (root, outside string, ok bool) {
	take := func(r, host string) {
		if below(path, r) && len(r) > len(root) {
			root, outside, ok = r, filepath.Join(host, strings.TrimPrefix(path, r)), true
		}
	}
	for _, m := range v.Maps {
		take(m.View, m.Host)
	}
	for _, s := range v.Same {
		take(s, s)
	}
	return root, outside, ok
}

// known says whether path is certainly a folder or looked at: in one of the
// view's folders, or on the way to one. Anything else may be a link in the view
// that can't be seen from outside.
func (v View) known(path string) bool {
	if _, _, ok := v.root(path); ok {
		return true
	}
	return slices.ContainsFunc(v.Maps, func(m Mapping) bool { return below(m.View, path) }) ||
		slices.ContainsFunc(v.Same, func(s string) bool { return below(s, path) })
}

func (v View) refusal(p string) error {
	use := ""
	if len(v.Same) > 0 {
		use = v.Same[0]
	} else if len(v.Maps) > 0 {
		use = v.Maps[0].View
	}
	return refusePath(p, " can't be mounted: on this machine Docker sees other files at that path than you do. "+
		"Use a folder below "+use+".")
}

// Resolve gives the path outside of what the agent sees at p, or a *Refusal.
// p is cleaned as Docker cleans it and then walked part by part; a link is
// followed as the agent sees it. What isn't there yet stays as it is.
func (v View) Resolve(p string) (string, error) { return v.resolveFor(p, "") }

// resolveFor is Resolve for a gate that listens at own, where that is not "".
// Its socket and the folder that holds only that are opened although a hidden
// folder lies above them.
func (v View) resolveFor(p, own string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", v.refusal(p)
	}
	todo := strings.Split(filepath.Clean(p), "/")
	at, links := "/", 0 // at is what is walked, as the agent names it
	for len(todo) > 0 {
		part := todo[0]
		todo = todo[1:]
		switch part {
		case "", ".":
			continue
		case "..": // only from a link's target
			if !v.known(at) {
				return "", v.refusal(p)
			}
			at = filepath.Dir(at)
			continue
		}
		next := filepath.Join(at, part)
		root, outside, ok := v.root(next)
		// a folder of the view itself is mounted there, so it is no link
		if !ok || next == root {
			at = next
			continue
		}
		fi, err := os.Lstat(outside)
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			at = next
		case err != nil:
			return "", v.refusal(p)
		case fi.Mode()&fs.ModeSymlink == 0:
			at = next
		default:
			target, err := os.Readlink(outside)
			if links++; err != nil || links > linkLimit {
				return "", v.refusal(p)
			}
			if filepath.IsAbs(target) {
				at = "/"
			}
			todo = append(strings.Split(target, "/"), todo...)
		}
	}
	_, outside, ok := v.root(at)
	if !ok {
		return "", v.refusal(p)
	}
	if inner := v.otherInside(at, outside); inner != "" {
		return "", refusePath(p, " can't be mounted as a whole: in it "+inner+
			" is another folder for you than for Docker. Mount the folders in it one by one.")
	}
	real, hidden := followed(outside), v.Hide
	if mine, folder := ownPlace(own, real); mine != "" {
		outside = mine
		// what lies above the folder does not count for it; the rest does
		hidden = slices.DeleteFunc(slices.Clone(hidden), func(h string) bool {
			h = followed(h)
			return h != folder && below(folder, h)
		})
	}
	if err := refuseHidden(p, real, hidden); err != nil {
		return "", err
	}
	return outside, nil
}

// ownPlace says whether real is the socket at own or the folder that holds it,
// and then gives the gate's own name for it, which is what Docker is to get,
// and where that folder lies. Links are followed only to above the folder: what
// stands at the folder's or the socket's name later leads nowhere else.
//
// The folder holds the socket alone: the gate puts nothing else into D/a. That
// the task can't replace the socket after this look rests on D/a being shown to
// it read-only.
func ownPlace(own, real string) (mine, folder string) {
	if own == "" {
		return "", ""
	}
	dir := filepath.Dir(own)
	folder = filepath.Join(followed(filepath.Dir(dir)), filepath.Base(dir))
	switch real {
	case folder:
		return dir, folder
	case filepath.Join(folder, filepath.Base(own)):
		return own, folder
	}
	return "", ""
}

// otherInside names a folder of the view below at, the agent's path of a source
// that lies at outside, where Docker would show something else than the agent
// sees: one that isn't at the place outside that the source's own gives it.
func (v View) otherInside(at, outside string) string {
	roots := make([]string, 0, len(v.Maps)+len(v.Same))
	for _, m := range v.Maps {
		roots = append(roots, m.View)
	}
	for _, r := range append(roots, v.Same...) {
		if r == at || !below(r, at) {
			continue
		}
		if _, host, _ := v.root(r); host != filepath.Join(outside, strings.TrimPrefix(r, at)) {
			return r
		}
	}
	return ""
}

func refusePath(p, why string) error {
	return &Refusal{Code: "path-refused", Text: "optio: " + p + why}
}

// followed is path with its links followed outside. What isn't there, or can't
// be looked at, keeps its name.
func followed(path string) string {
	rest := ""
	for at := filepath.Clean(path); at != "/"; at = filepath.Dir(at) {
		if real, err := filepath.EvalSymlinks(at); err == nil {
			return filepath.Join(real, rest)
		}
		rest = filepath.Join(filepath.Base(at), rest)
	}
	return filepath.Join("/", rest)
}

// refuseHidden refuses the source p, which lies at real outside, if it is one of
// hidden, lies below one or holds one.
func refuseHidden(p, real string, hidden []string) error {
	for _, h := range hidden {
		if below(real, followed(h)) {
			return refusePath(p, " can't be mounted: it isn't open to you here.")
		}
	}
	for _, h := range hidden {
		if below(followed(h), real) {
			return refuseHolding(p, h)
		}
	}
	return nil
}

func refuseHolding(p, hidden string) error {
	return refusePath(p, " can't be mounted: it holds "+hidden+", which isn't open to you here.")
}
