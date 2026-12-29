package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"syscall"
	"testing"
)

func TestViewAndKeepDirFlags(t *testing.T) {
	words := []string{"start", "--record", "R", "--dir", "D", "--label", "V", "--upstream", "S", "--count-only"}
	with := func(more ...string) []string { return append(append([]string{}, words...), more...) }
	for _, argv := range [][]string{
		with("--map", "/tmp"), with("--map", "/tmp="), with("--map", "=/x"), with("--map", "tmp=/x"), with("--map", "/tmp=x"),
		with("--map", "/tmp/=/x"), with("--map", "/tmp=/x/../y"), with("--map", ""),
		with("--same", "x"), with("--same", "/x/"), with("--same", "//x"), with("--same", ""),
	} {
		calls := spy(t, nil, nil)
		var out bytes.Buffer
		if code := run(argv, &out); code != 2 || len(*calls) != 0 {
			t.Errorf("%q: exit %d, %v", argv, code, *calls)
		}
	}
	for _, name := range []string{"start", "serve"} {
		calls := spy(t, nil, nil)
		var out bytes.Buffer
		argv := with("--map", "/tmp=/a=b", "--same", "/w", "--map", "/var/tmp=/a", "--same", "/", "--buildx-keep-dir")
		argv[0] = name
		if code := run(argv, &out); code != 0 {
			t.Fatal(out.String())
		}
		o := (*calls)[1].(StartOptions)
		want := StartOptions{Record: "R", Dir: "D", Label: "V", Upstream: "S", CountOnly: true,
			Maps: []Mapping{{"/tmp", "/a=b"}, {"/var/tmp", "/a"}}, Same: []string{"/w", "/"}, BuildxKeepDir: true}
		if !reflect.DeepEqual(o, want) {
			t.Errorf("%+v", o)
		}
		// and serve is given them as start was
		calls = spy(t, nil, nil)
		if run(serveArgs(o), &out); !reflect.DeepEqual((*calls)[1], want) {
			t.Errorf("%+v", (*calls)[1])
		}
	}
}

func (e *env) create(source string) answer {
	e.t.Helper()
	c := unixClient(filepath.Join(e.o.Dir, agentSocket))
	r, err := c.Post("http://docker/containers/create", "application/json",
		bytes.NewReader([]byte(`{"Image":"x","HostConfig":{"Binds":[`+text(source+":/c")+`]}}`)))
	if err != nil {
		e.t.Fatal(err)
	}
	defer r.Body.Close()
	var b bytes.Buffer
	b.ReadFrom(r.Body)
	return answer{r.StatusCode, b.String()}
}

func TestAGateStartedAgainByItsRecordJudgesAlike(t *testing.T) {
	for _, only := range []bool{false, true} {
		e := newEnv(t)
		if only {
			e = countEnv(t)
		}
		short := shortDir(t)
		e.o.Maps, e.o.Same = []Mapping{{"/tmp", short}}, []string{"/srv/work"}
		e.mustStart()
		if a := e.create("/etc"); a.status != 403 {
			t.Fatal(only, a)
		}
		if a := e.create("/tmp/x"); a.status != 201 {
			t.Fatal(only, a)
		}
		var r gateRecord
		b, _ := os.ReadFile(e.o.Record)
		json.Unmarshal(b, &r)
		if r.View == nil || !reflect.DeepEqual(*r.View, View{Maps: e.o.Maps, Same: e.o.Same}) {
			t.Errorf("record %s", b)
		}

		// again, by the record: no word of the view
		e.o.Maps, e.o.Same, e.o.Keep = nil, nil, true
		e.mustStart()
		if a := e.create("/etc"); a.status != 403 {
			t.Error(only, "started again it judges no more", a)
		}
		b, _ = os.ReadFile(e.o.Record)
		if !bytes.Contains(b, []byte(`"maps"`)) {
			t.Errorf("record %s", b)
		}

		// a new run says anew what it sees
		e.o.Keep = false
		e.mustStart()
		if a := e.create("/etc"); a.status != 201 {
			t.Error(only, a)
		}
		b, _ = os.ReadFile(e.o.Record)
		if bytes.Contains(b, []byte(`"maps"`)) || bytes.Contains(b, []byte(`"same"`)) || bytes.Contains(b, []byte(`buildx`)) {
			t.Errorf("record %s", b)
		}
	}
}

// keptFolder makes the buildx folder as somebody else does who mounts it, with
// content that only a look into it can remove.
func (e *env) keptFolder() fs.FileInfo {
	e.t.Helper()
	b := buildxDir(e.o.Dir)
	if err := os.Mkdir(b, 0o700); err != nil {
		e.t.Fatal(err)
	}
	e.fill()
	fi, err := os.Stat(b)
	if err != nil {
		e.t.Fatal(err)
	}
	return fi
}

func (e *env) fill() {
	e.t.Helper()
	deep := filepath.Join(buildxDir(e.o.Dir), "a", "b")
	if err := os.MkdirAll(deep, 0o700); err != nil {
		e.t.Fatal(err)
	}
	os.WriteFile(filepath.Join(deep, "f"), []byte("x"), 0o400)
	os.WriteFile(filepath.Join(buildxDir(e.o.Dir), ".hidden"), nil, 0o600)
	os.Chmod(deep, 0o500)
}

// emptied says that the folder is still the one it was, with nothing in it.
func (e *env) emptied(what string, was fs.FileInfo) {
	e.t.Helper()
	fi, err := os.Lstat(buildxDir(e.o.Dir))
	if err != nil || !os.SameFile(was, fi) || fi.Sys().(*syscall.Stat_t).Ino != was.Sys().(*syscall.Stat_t).Ino {
		e.t.Fatal(what, "not the same folder", err)
	}
	if in, _ := os.ReadDir(buildxDir(e.o.Dir)); len(in) != 0 {
		e.t.Error(what, "not empty", in)
	}
}

func TestTheKeptBuildxFolderIsEmptiedAndStays(t *testing.T) {
	for _, only := range []bool{false, true} {
		e := newEnv(t)
		if only {
			e = countEnv(t)
		}
		e.o.BuildxKeepDir = true
		// a file of a link's target is not touched
		outside := filepath.Join(shortDir(t), "outside")
		os.WriteFile(outside, nil, 0o600)
		was := e.keptFolder()
		os.Symlink(filepath.Dir(outside), filepath.Join(buildxDir(e.o.Dir), "link"))

		m := e.mustStart()
		e.emptied("start", was)
		if !exists(outside) {
			t.Fatal("removed through a link")
		}
		if (m["buildxConfig"] == buildxDir(e.o.Dir)) == only {
			t.Error(only, m)
		}

		e.fill()
		e.o.Keep = true
		e.mustStart()
		if !exists(filepath.Join(buildxDir(e.o.Dir), "a")) {
			t.Error("a gate started again emptied the folder")
		}
		e.emptiedBy("stop", was, func() map[string]any { return e.stop() })

		e.o.Keep = false
		e.fill()
		e.mustStart()
		e.emptied("take-over", was)

		e.emptiedBy("end", was, func() map[string]any { return e.end(0, 10) })
		if exists(e.o.Record) {
			t.Error("record left")
		}
	}
}

func (e *env) emptiedBy(what string, was fs.FileInfo, do func() map[string]any) {
	e.t.Helper()
	e.fill()
	if m := do(); m["ok"] != true || len(m["left"].([]any)) != 0 {
		e.t.Fatal(what, m)
	}
	e.emptied(what, was)
}

// A take-over by a gate elsewhere leaves the earlier folder, emptied.
func TestAStartElsewhereKeepsTheEarlierKeptFolder(t *testing.T) {
	e := countEnv(t)
	e.o.BuildxKeepDir = true
	was := e.keptFolder()
	e.mustStart()
	e.fill()
	first := e.o
	e.o.Dir, e.o.BuildxKeepDir = filepath.Join(shortDir(t), "E"), false
	e.mustStart()
	e.o = first
	e.emptied("start elsewhere", was)
}

func TestAKeptFolderThatIsNoneOfOursIsRefused(t *testing.T) {
	for name, make := range map[string]func(b, other string){
		"missing": func(b, other string) {},
		"a link":  func(b, other string) { os.Symlink(other, b) },
		"a file":  func(b, other string) { os.WriteFile(b, nil, 0o600) },
	} {
		for _, only := range []bool{false, true} {
			e := newEnv(t)
			if only {
				e = countEnv(t)
			}
			e.o.BuildxKeepDir = true
			other := shortDir(t)
			os.WriteFile(filepath.Join(other, "f"), nil, 0o600)
			b := buildxDir(e.o.Dir)
			make(b, other)
			before, _ := os.Lstat(b)
			if m := e.start(); m["ok"] != false || m["error"] != "dir-refused" {
				t.Error(name, only, m)
			}
			after, _ := os.Lstat(b)
			if (before == nil) != (after == nil) || before != nil && !os.SameFile(before, after) {
				t.Error(name, "it was touched")
			}
			if !exists(filepath.Join(other, "f")) {
				t.Error(name, "emptied through the link")
			}
		}
	}
}

// What takes the folder's place while the gate runs is left alone.
func TestStopAndEndLeaveWhatTookTheKeptFoldersPlace(t *testing.T) {
	e := countEnv(t)
	e.o.BuildxKeepDir = true
	e.keptFolder()
	e.mustStart()
	other := shortDir(t)
	os.WriteFile(filepath.Join(other, "f"), nil, 0o600)
	b := buildxDir(e.o.Dir)
	os.Rename(b, b+".moved")
	os.Symlink(other, b)
	e.stop()
	e.end(0, 10)
	if fi, err := os.Lstat(b); err != nil || fi.Mode()&fs.ModeSymlink == 0 || !exists(filepath.Join(other, "f")) {
		t.Error("touched", err)
	}
}

func unixClient(socket string) *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}}}
}

func (e *env) end(grace, limit int) map[string]any {
	e.t.Helper()
	return e.run("end", "--record", e.o.Record, "--grace-s", strconv.Itoa(grace), "--limit-s", strconv.Itoa(limit))
}
