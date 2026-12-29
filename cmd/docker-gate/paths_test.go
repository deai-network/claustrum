package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// closedView is a view and the folders outside that stand behind it: the view's
// /tmp and /var/tmp are short, its work is the same folder outside, and a
// folder that stands for the gate's is shown at /run/optio-docker/a.
type closedView struct {
	View
	short, work, gate string
}

func newClosedView(t *testing.T, gate string) closedView {
	t.Helper()
	root := shortDir(t)
	// The working folder has the same path in the view and outside, so it must
	// not lie below /tmp, which the view maps: it is made beside the sources.
	here, err := os.MkdirTemp(".", "view")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.Chmod(filepath.Join(here, "work", "closed"), 0o700)
		os.RemoveAll(here)
	})
	if here, err = filepath.Abs(here); err != nil {
		t.Fatal(err)
	}
	c := closedView{short: filepath.Join(root, "short"), work: filepath.Join(here, "work"), gate: gate}
	for _, d := range []string{c.short, c.work, filepath.Join(c.work, "sub")} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	c.View = View{Maps: []Mapping{{"/tmp", c.short}, {"/var/tmp", c.short}, {"/run/optio-docker/a", gate}},
		Same: []string{c.work}}
	return c
}

func link(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}

func (c closedView) refusal(p string) string {
	return "optio: " + p + " can't be mounted: on this machine Docker sees other files at that path than you do. Use a folder below " + c.work + "."
}

// rows are sources as the agent names them, each with what Docker gets; "" is a
// refusal.
func (c closedView) rows(t *testing.T) map[string]string {
	t.Helper()
	w := c.work
	link(t, "/tmp/y", filepath.Join(w, "to-tmp"))
	link(t, "/etc", filepath.Join(w, "to-etc"))
	link(t, "self", filepath.Join(w, "self"))
	link(t, "sub", filepath.Join(w, "rel"))
	link(t, "../..", filepath.Join(w, "sub", "up"))
	link(t, "../sub/../../x", filepath.Join(w, "sub", "out"))
	link(t, "/tmp/abs", filepath.Join(c.short, "first"))
	link(t, w+"/sub", filepath.Join(c.short, "abs"))
	link(t, "/bin/../tmp", filepath.Join(w, "unknown-up"))
	// forty links are followed, one more is not
	link(t, "sub", filepath.Join(w, "l1"))
	for i := 2; i <= 41; i++ {
		link(t, "l"+itoa(i-1), filepath.Join(w, "l"+itoa(i)))
	}
	if err := os.WriteFile(filepath.Join(w, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"/tmp":                  c.short,
		"/tmp/x":                c.short + "/x",
		"/var/tmp/x/deep":       c.short + "/x/deep",
		"/tmp/x/../z":           c.short + "/z",
		"/tmp//x/./":            c.short + "/x",
		w:                       w,
		w + "/sub":              w + "/sub",
		w + "/not/there/yet":    w + "/not/there/yet",
		w + "/file/x":           w + "/file/x",
		w + "/to-tmp":           c.short + "/y",
		w + "/to-tmp/z":         c.short + "/y/z",
		w + "/rel":              w + "/sub",
		"/tmp/first":            w + "/sub",
		"/run/optio-docker/a/d": c.gate + "/d",
		"/run/optio-docker/a":   c.gate,
		w + "/l40":              w + "/sub",
		w + "/l41":              "",
		w + "/to-etc":           "",
		w + "/to-etc/passwd":    "",
		w + "/self":             "",
		w + "/sub/up":           "",
		w + "/sub/out":          "",
		w + "/unknown-up":       "",
		"/":                     "",
		"/etc":                  "",
		"/tmp/..":               "",
		"/tmp/../etc":           "",
		"/var":                  "",
		"/run/optio-docker":     "",
		filepath.Dir(w):         "",
		w + "/..":               "",
		w + "x":                 "",
		"/tmpx":                 "",
		"relative":              "",
		"~/x":                   "",
		"":                      "",
	}
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func TestResolve(t *testing.T) {
	c := newClosedView(t, "/elsewhere/a")
	for p, want := range c.rows(t) {
		got, err := c.Resolve(p)
		switch {
		case want != "" && (err != nil || got != want):
			t.Errorf("%s: %q %v, want %q", p, got, err, want)
		case want == "" && (err == nil || err.Error() != c.refusal(p)):
			t.Errorf("%s: %q %v, want a refusal", p, got, err)
		}
	}
}

func TestResolveTheLongestRootDecides(t *testing.T) {
	root := shortDir(t)
	v := View{Maps: []Mapping{{"/tmp", root + "/short"}}, Same: []string{"/tmp/project", "/"}}
	for p, want := range map[string]string{"/tmp/a": root + "/short/a", "/tmp/project/a": "/tmp/project/a", "/nowhere/a": "/nowhere/a"} {
		if got, err := v.Resolve(p); err != nil || got != want {
			t.Errorf("%s: %q %v", p, got, err)
		}
	}
	v = View{Maps: []Mapping{{"/tmp", root}}}
	if _, err := v.Resolve("/etc"); err == nil || !strings.HasSuffix(err.Error(), "Use a folder below /tmp.") {
		t.Error("without --same the first mapped folder is named:", err)
	}
}

// What can't be looked at is not mounted.
func TestResolveRefusesWhatItCannotSee(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root sees all")
	}
	c := newClosedView(t, "/elsewhere/a")
	closed := filepath.Join(c.work, "closed")
	if err := os.Mkdir(closed, 0); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Resolve(closed + "/x"); err == nil {
		t.Error(got)
	}
}

func viewGate(t *testing.T, counting bool) (*testGate, closedView) {
	t.Helper()
	h := newTestGate(t)
	if counting {
		h = countOnly(t)
	}
	c := newClosedView(t, filepath.Dir(h.socket))
	h.g.View = &c.View
	return h, c
}

func text(s string) string { b, _ := json.Marshal(s); return string(b) }

// bodies are the three ways a source comes to Docker. sentSource reads it back.
var bodies = []struct {
	name, path string
	body       func(source string) string
	source     func(sent map[string]any) string
}{
	{"binds", "/containers/create",
		func(s string) string { return `{"Image":"x","HostConfig":{"binds":[` + text(s+":/c:ro") + `]}}` },
		func(m map[string]any) string {
			return strings.TrimSuffix(at(m, "HostConfig", "Binds", 0).(string), ":/c:ro")
		}},
	{"mounts", "/containers/create",
		func(s string) string {
			return `{"Image":"x","HostConfig":{"Mounts":[{"type":"bind","source":` + text(s) + `,"Target":"/c"}]}}`
		},
		func(m map[string]any) string { return at(m, "HostConfig", "Mounts", 0, "Source").(string) }},
	{"binds at the top", "/containers/create",
		func(s string) string { return `{"Image":"x","Binds":[` + text(s+":/c") + `]}` },
		func(m map[string]any) string { return strings.TrimSuffix(at(m, "Binds", 0).(string), ":/c") }},
	{"a volume of its own", "/volumes/create",
		func(s string) string {
			return `{"Name":"v","driverOpts":{"type":"none","o":"ro,bind","device":` + text(s) + `}}`
		},
		func(m map[string]any) string { return at(m, "DriverOpts", "device").(string) }},
	{"a mount's volume", "/containers/create",
		func(s string) string {
			return `{"Image":"x","HostConfig":{"Mounts":[{"Type":"volume","Source":"v","Target":"/c","volumeOptions":{"driverconfig":{"Name":"local","options":{"o":"rbind","device":` + text(s) + `}}}}]}}`
		},
		func(m map[string]any) string {
			return at(m, "HostConfig", "Mounts", 0, "VolumeOptions", "DriverConfig", "Options", "device").(string)
		}},
}

func at(v any, keys ...any) any {
	for _, k := range keys {
		switch k := k.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			if l, _ := v.([]any); k < len(l) {
				v = l[k]
			} else {
				v = nil
			}
		}
	}
	if v == nil {
		return "(none)"
	}
	return v
}

func TestSourcesAreResolvedOrRefused(t *testing.T) {
	for _, counting := range []bool{false, true} {
		for _, b := range bodies {
			h, c := viewGate(t, counting)
			link(t, "/tmp/y", filepath.Join(c.work, "to-tmp"))
			link(t, "/etc", filepath.Join(c.work, "to-etc"))
			for source, want := range map[string]string{
				"/tmp/x":                c.short + "/x",
				c.work + "/to-tmp":      c.short + "/y",
				"/run/optio-docker/a/d": h.socket,
			} {
				seen := len(h.f.requestsTo("POST", b.path))
				if a := h.do("POST", "/v1.45"+b.path, b.body(source)); a.status != 201 {
					t.Fatalf("%v %s %s: %d %s", counting, b.name, source, a.status, a.body)
				}
				var m map[string]any
				json.Unmarshal(h.f.requestsTo("POST", b.path)[seen].Body, &m)
				if got := b.source(m); got != want {
					t.Errorf("%v %s %s: %q, want %q", counting, b.name, source, got, want)
				}
			}
			before := len(h.changes())
			for _, source := range []string{"/etc", c.work + "/to-etc", "/tmp/../etc"} {
				h.refused(h.do("POST", b.path, b.body(source)), c.refusal(source))
			}
			if after := len(h.changes()); after != before {
				t.Error(b.name, "a refused request reached Docker", h.changes())
			}
		}
	}
}

// Docker's own socket is put out first, as without a view; what is not a path of
// the machine passes. A relative source of a bind and "~" are no paths to
// Docker's API: in Binds a source that is not absolute is a volume's name (and
// Docker refuses one like "./x" or "~" as a name), and a mount of type bind with
// one is Docker's to refuse. A subpath lies inside a volume or an image, which
// Docker keeps it in.
func TestWhatPassesBesideAView(t *testing.T) {
	for _, counting := range []bool{false, true} {
		h, c := viewGate(t, counting)
		body := `{"Image":"x","HostConfig":{"Binds":[` + text(h.f.socket+":/var/run/docker.sock") + `,"vol:/v","./x:/r","~:/h","/anonymous"],` +
			`"Tmpfs":{"/t":""},"Devices":[{"PathOnHost":"/dev/null"}],"Mounts":[` +
			`{"Type":"bind","Source":` + text(h.f.socket) + `,"Target":"/s"},` +
			`{"Type":"bind","Source":"rel","Target":"/a"},{"Type":"bind","Source":"~/x","Target":"/b"},` +
			`{"Type":"volume","Source":"vol","Target":"/u","VolumeOptions":{"Subpath":"etc"}},` +
			`{"Type":"image","Source":"x","Target":"/i","ImageOptions":{"Subpath":"etc"}},` +
			`{"Type":"tmpfs","Target":"/m"},` +
			`{"Type":"volume","Source":"n","Target":"/n","VolumeOptions":{"DriverConfig":{"Options":{"type":"nfs","o":"addr=1","device":":/srv"}}}}]}}`
		if a := h.do("POST", "/containers/create?name=p", body); a.status != 201 {
			t.Fatalf("%d %s", a.status, a.body)
		}
		got := h.f.get("p")
		want := []string{h.socket + ":/var/run/docker.sock", "vol:/v", "./x:/r", "~:/h", "/anonymous"}
		if strings.Join(got.Binds, " ") != strings.Join(want, " ") {
			t.Error(got.Binds)
		}
		for i, source := range []any{h.socket, "rel", "~/x", "vol", "x", nil, "n"} {
			if got.Mounts[i]["Source"] != source {
				t.Error(i, got.Mounts[i])
			}
		}
		for _, body := range []string{
			`{"Name":"a"}`,
			`{"Name":"b","Driver":"other","DriverOpts":{"o":"bind","device":"/etc"}}`,
			`{"Name":"c","DriverOpts":{"type":"tmpfs","device":"tmpfs"}}`,
		} {
			if a := h.do("POST", "/volumes/create", body); a.status != 201 {
				t.Error(body, a)
			}
		}
		// a device of a bind that is not absolute would be taken from where
		// Docker runs
		h.refused(h.do("POST", "/volumes/create", `{"Name":"d","DriverOpts":{"o":"bind","device":"etc"}}`), c.refusal("etc"))
		// an update and an exec name nothing to be mounted and pass as before
		ran := h.container(true, fakeContainer{Name: "ran", Status: "exited", Memory: 512 * mib})
		if a := h.do("POST", "/containers/"+ran+"/update", `{"RestartPolicy":{"Name":"no"}}`); a.status != 200 {
			t.Error("update", a)
		}
		exec := `{"Cmd":["true"]}`
		h.do("POST", "/containers/"+ran+"/exec", exec)
		if got := h.f.requestsTo("POST", "/containers/*/exec"); len(got) != 1 || string(got[0].Body) != exec {
			t.Error("exec", got)
		}
		for _, p := range []string{"/build", "/session"} {
			if a := h.do("POST", "/v1.45"+p, ""); counting && a.status != 200 {
				t.Error(p, a)
			}
		}
	}
}

// A ":" in what a link leads to would be read by Docker as the end of a bind's
// source.
func TestAResolvedPathWithAColonIsNotPutIntoABind(t *testing.T) {
	h, c := viewGate(t, true)
	link(t, "/tmp/a:b", filepath.Join(c.work, "colon"))
	h.refused(h.do("POST", "/containers/create", bodies[0].body(c.work+"/colon")), c.refusal(c.work+"/colon"))
}

// What compose sends for a service with its folder, a file below /tmp and a
// named volume.
func TestAComposeProjectsBody(t *testing.T) {
	h, c := viewGate(t, false)
	body := `{"Hostname":"","Image":"x","Labels":{"com.docker.compose.project":"p"},` +
		`"HostConfig":{"Binds":[` + text(c.work+"/sub:/app:rw") + `,"p_data:/data:rw"],"NetworkMode":"p_default",` +
		`"Mounts":[{"Type":"bind","Source":"/tmp/conf","Target":"/conf","BindOptions":{"CreateMountpoint":true}}]},` +
		`"NetworkingConfig":{"EndpointsConfig":{"p_default":{"Aliases":["web"]}}}}`
	if a := h.do("POST", "/v1.45/containers/create?name=p-web-1", body); a.status != 201 {
		t.Fatalf("%d %s", a.status, a.body)
	}
	got := h.f.get("p-web-1")
	if got.Binds[0] != c.work+"/sub:/app:rw" || got.Binds[1] != "p_data:/data:rw" || got.Mounts[0]["Source"] != c.short+"/conf" {
		t.Error(got.Binds, got.Mounts)
	}
}

func TestWithoutAViewSourcesAreLeftAlone(t *testing.T) {
	for _, b := range bodies {
		h := countOnly(t)
		if a := h.do("POST", b.path, b.body("/etc/../etc")); a.status != 201 {
			t.Fatal(b.name, a)
		}
		var m map[string]any
		json.Unmarshal(h.f.requestsTo("POST", b.path)[0].Body, &m)
		if got := b.source(lower(m, b.name)); got != "/etc/../etc" {
			t.Error(b.name, got)
		}
	}
}

// lower gives the fields that were not judged, and so kept their names, the
// names that the readers of bodies ask for.
func lower(m map[string]any, name string) map[string]any {
	s, _ := json.Marshal(m)
	r := strings.NewReplacer(`"binds":`, `"Binds":`, `"driverOpts":`, `"DriverOpts":`, `"volumeOptions":`, `"VolumeOptions":`,
		`"driverconfig":`, `"DriverConfig":`, `"options":`, `"Options":`, `"source":`, `"Source":`)
	var out map[string]any
	json.Unmarshal([]byte(r.Replace(string(s))), &out)
	return out
}
