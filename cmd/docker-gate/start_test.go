package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

var built struct{ dir, path string }

func TestMain(m *testing.M) {
	code := m.Run()
	if built.dir != "" {
		os.RemoveAll(built.dir)
	}
	os.Exit(code)
}

// program builds docker-gate once: "start" runs itself, and a pid is only ended
// when its program is a docker-gate.
func program(t *testing.T) string {
	t.Helper()
	if built.path == "" {
		dir, err := os.MkdirTemp("", "bin")
		if err != nil {
			t.Fatal(err)
		}
		built.dir = dir
		path := filepath.Join(dir, "docker-gate")
		if out, err := exec.Command("go", "build", "-o", path, ".").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		built.path = path
	}
	return built.path
}

type env struct {
	t      *testing.T
	f      *fakeDocker
	o      StartOptions
	limits string // the file the limit command appends to
}

func newEnv(t *testing.T) *env {
	t.Helper()
	f := newFakeDocker(t)
	tmp := shortDir(t)
	limits := filepath.Join(tmp, "limits")
	e := &env{t: t, f: f, limits: limits, o: StartOptions{
		Record: filepath.Join(tmp, "records", "v.json"), Dir: filepath.Join(shortDir(t), "D"), Label: "v",
		Upstream: f.socket, BudgetMB: 4096, Builds: "refuse",
		LimitCmd: `echo "$1" >> ` + limits, UsageCmd: "echo 104857600 0"}}
	// the gates this test started, by their recorded pid
	t.Cleanup(func() { kill(e.pid()) })
	return e
}

func kill(pid int) {
	if pid > 0 {
		syscall.Kill(pid, syscall.SIGKILL)
		gone(pid)
	}
}

func gone(pid int) bool {
	for range 300 {
		b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
		if err != nil || len(b) == 0 {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func (e *env) pid() int {
	b, _ := os.ReadFile(filepath.Join(e.o.Dir, pidFile))
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

func (e *env) limit() string {
	b, _ := os.ReadFile(e.limits)
	w := strings.Fields(string(b))
	if len(w) == 0 {
		return ""
	}
	return w[len(w)-1]
}

// run runs the built program and returns its one line.
func (e *env) run(args ...string) map[string]any {
	e.t.Helper()
	var out bytes.Buffer
	cmd := exec.Command(program(e.t), args...)
	cmd.Stdout = &out
	cmd.Run()
	return oneLine(e.t, &out)
}

func (e *env) start() map[string]any {
	e.t.Helper()
	args := serveArgs(e.o)
	args[0] = "start"
	return e.run(args...)
}

func (e *env) mustStart() map[string]any {
	e.t.Helper()
	m := e.start()
	if m["ok"] != true {
		log, _ := os.ReadFile(filepath.Join(e.o.Dir, logFile))
		e.t.Fatalf("start: %v\n%s", m, log)
	}
	return m
}

func ended(m map[string]any) (out []string) {
	l, _ := m["ended"].([]any)
	for _, v := range l {
		out = append(out, v.(string))
	}
	slices.Sort(out)
	return
}

func unixGet(socket, path string) (string, error) {
	c := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true,
		Dial: func(_, _ string) (net.Conn, error) { return net.Dial("unix", socket) }}}
	r, err := c.Get("http://docker" + path)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	return string(b), err
}

func TestStartRunsAGateOfItsOwn(t *testing.T) {
	e := newEnv(t)
	t.Setenv("HOME", "/nowhere")
	m := e.mustStart()
	socket := filepath.Join(e.o.Dir, agentSocket)
	if m["socket"] != socket || m["ended"] == nil || len(ended(m)) != 0 {
		t.Fatalf("%v", m)
	}
	if got, err := unixGet(socket, "/_ping"); got != "OK" {
		t.Fatal(got, err)
	}
	if e.limit() != "4096" {
		t.Error("limit", e.limit())
	}
	pid := e.pid()
	proc := "/proc/" + strconv.Itoa(pid)
	if cwd, _ := os.Readlink(proc + "/cwd"); cwd != "/" {
		t.Error("cwd", cwd)
	}
	if in, _ := os.Readlink(proc + "/fd/0"); in != "/dev/null" {
		t.Error("input", in)
	}
	for _, fd := range []string{"/fd/1", "/fd/2"} {
		if out, _ := os.Readlink(proc + fd); out != filepath.Join(e.o.Dir, logFile) {
			t.Error("output", out)
		}
	}
	environ, _ := os.ReadFile(proc + "/environ")
	if strings.Contains("\x00"+string(environ), "\x00HOME=") {
		t.Error("HOME is set")
	}
	if sid, _ := syscall.Getpgid(pid); sid != pid {
		t.Error("not in a session of its own")
	}
	if fi, err := os.Stat(e.o.Dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Error("folder", fi, err)
	}
	var r gateRecord
	b, _ := os.ReadFile(e.o.Record)
	json.Unmarshal(b, &r)
	want := gateRecord{V: 1, Dir: e.o.Dir, Label: "v", Upstream: e.o.Upstream, Program: program(t)}
	if r != want {
		t.Errorf("record %+v", r)
	}
	if m := e.run("status", "--dir", e.o.Dir); m["agentMb"] != 4096.0 {
		t.Error(m)
	}
	if m := e.run("set-budget", "--dir", e.o.Dir, "--budget-mb", "2048"); m["agentMb"] != 2048.0 || e.limit() != "2048" {
		t.Error(m, e.limit())
	}
}

func TestStartLeavesNoOpenPipe(t *testing.T) {
	e := newEnv(t)
	args := serveArgs(e.o)
	args[0] = "start"
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	cmd := exec.Command(program(t), args...)
	cmd.ExtraFiles = []*os.File{write}                        // fd 3, not closed on exec
	cmd.Stdout, cmd.Stderr = &bytes.Buffer{}, &bytes.Buffer{} // pipes too
	cmd.WaitDelay = 3 * time.Second
	err = cmd.Run()
	write.Close()
	if err != nil {
		t.Fatal(err, cmd.Stdout)
	}
	read.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := read.Read(make([]byte, 1)); err != io.EOF {
		t.Fatal("the gate holds a pipe of the caller:", err)
	}
}

func crashed(t *testing.T) (*env, int) {
	t.Helper()
	e := newEnv(t)
	e.mustStart()
	e.f.add(ofTask("db", 1024))
	e.f.add(fakeContainer{Name: "other", Status: "running", Memory: 1 << 30})
	nc := e.f.client()
	r, err := nc.Post("http://docker/networks/create", "application/json",
		strings.NewReader(`{"Name":"net","Labels":{"optio.task":"v"}}`))
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	pid := e.pid()
	return e, pid
}

func (e *env) networks() string {
	s, _ := unixGet(e.f.socket, "/networks")
	return strings.TrimSpace(s)
}

func TestStartEndsWhatACrashedRunLeft(t *testing.T) {
	e, old := crashed(t)
	m := e.mustStart()
	if !slices.Equal(ended(m), []string{"db"}) {
		t.Error(m)
	}
	if !gone(old) || e.pid() == old {
		t.Error("the old gate lives")
	}
	if e.f.get("db").Status != "" || e.f.get("other").Status != "running" || e.networks() != "[]" {
		t.Error("left:", e.f.get("db").Status, e.networks())
	}
	if e.limit() != "4096" {
		t.Error("limit", e.limit())
	}
}

func TestAHungGateIsEndedByItsPid(t *testing.T) {
	e := newEnv(t)
	e.mustStart()
	old := e.pid()
	t.Cleanup(func() { kill(old) })
	syscall.Kill(old, syscall.SIGSTOP)
	e.mustStart()
	if !gone(old) {
		t.Error("the hung gate lives")
	}
}

func TestKeepEndsNothing(t *testing.T) {
	e, old := crashed(t)
	kill(old)
	e.o.Keep = true
	m := e.mustStart()
	if len(ended(m)) != 0 || m["ended"] == nil {
		t.Error(m)
	}
	if e.f.get("db").Status != "running" || e.networks() == "[]" {
		t.Error("ended something")
	}
	if e.limit() != "3072" {
		t.Error("what runs is not counted: limit", e.limit())
	}
}

func TestAForeignPidIsNeverKilled(t *testing.T) {
	// another program, and a gate of another folder
	sleep := exec.Command("sleep", "60")
	if err := sleep.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sleep.Process.Kill(); sleep.Wait() })
	other := newEnv(t)
	other.mustStart()
	theirs := other.pid()
	for _, pid := range []int{sleep.Process.Pid, theirs} {
		e := newEnv(t)
		os.Mkdir(e.o.Dir, 0o700)
		os.WriteFile(filepath.Join(e.o.Dir, pidFile), []byte(strconv.Itoa(pid)), 0o600)
		e.mustStart()
		var s syscall.WaitStatus
		if n, _ := syscall.Wait4(sleep.Process.Pid, &s, syscall.WNOHANG, nil); n != 0 {
			t.Fatal("sleep was killed")
		}
		if b, _ := os.ReadFile("/proc/" + strconv.Itoa(theirs) + "/cmdline"); len(b) == 0 {
			t.Fatal("another folder's gate was killed")
		}
	}
}

func TestAFolderThatIsASymlinkIsRefused(t *testing.T) {
	e := newEnv(t)
	real := shortDir(t)
	os.WriteFile(filepath.Join(real, "keep"), nil, 0o600)
	if err := os.Symlink(real, e.o.Dir); err != nil {
		t.Fatal(err)
	}
	if m := e.start(); m["error"] != "dir-refused" {
		t.Fatal(m)
	}
	if l, _ := os.ReadDir(real); len(l) != 1 {
		t.Error("something was made there", l)
	}
	e.run("end", "--record", e.o.Record, "--grace-s", "0", "--limit-s", "5")
	if _, err := os.Stat(filepath.Join(real, "keep")); err != nil {
		t.Error("end removed it")
	}
	if _, err := os.Lstat(e.o.Dir); err != nil {
		t.Error("end removed the link")
	}
}

func TestStartWithoutDocker(t *testing.T) {
	e := newEnv(t)
	e.f.down()
	if m := e.start(); m["error"] != "no-docker" {
		t.Fatal(m)
	}
	if _, err := os.Stat(e.o.Record); err != nil {
		t.Error("the record is written first", err)
	}
}

func TestStartWhenTheLimitCannotBeSet(t *testing.T) {
	e := newEnv(t)
	e.o.LimitCmd = "exit 1"
	if m := e.start(); m["error"] != "limit-failed" {
		t.Fatal(m)
	}
	if _, err := os.Stat(filepath.Join(e.o.Dir, agentSocket)); err == nil {
		t.Error("a socket is left")
	}
}

// With --keep containers may be running: the agent never gets the whole budget.
func TestKeepNeverGivesTheAgentTheWholeBudget(t *testing.T) {
	e := newEnv(t)
	e.o.Keep = true
	e.f.add(ofTask("db", 1024))
	e.mustStart()
	b, _ := os.ReadFile(e.limits)
	for _, mb := range strings.Fields(string(b)) {
		if mb != "3072" {
			t.Fatalf("limits set: %q", b)
		}
	}
}

func TestNothingIsStoppedWhenTheLimitCannotBeSet(t *testing.T) {
	e := newEnv(t)
	e.o.Keep = true
	e.o.LimitCmd = "exit 1"
	e.f.add(ofTask("db", 1024))
	e.f.add(ofTask("big", 8192))
	if m := e.start(); m["error"] != "limit-failed" {
		t.Fatal(m)
	}
	if e.f.get("db").Status != "running" || e.f.get("big").Status != "running" {
		t.Error("stopped:", e.f.get("db").Status, e.f.get("big").Status)
	}
}

// A command line that names the folder is not enough: it has to be a docker-gate.
func TestAnotherProgramNamingTheFolderIsNeverKilled(t *testing.T) {
	e := newEnv(t)
	shell := exec.Command("sh", "-c", "sleep 60; true", "serve", "--dir", e.o.Dir)
	shell.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := shell.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-shell.Process.Pid, syscall.SIGKILL); shell.Wait() })
	os.Mkdir(e.o.Dir, 0o700)
	os.WriteFile(filepath.Join(e.o.Dir, pidFile), []byte(strconv.Itoa(shell.Process.Pid)), 0o600)
	e.mustStart()
	var s syscall.WaitStatus
	if n, _ := syscall.Wait4(shell.Process.Pid, &s, syscall.WNOHANG, nil); n != 0 {
		t.Fatal("it was killed")
	}
}

func TestStartDoesNotWaitForSlowStops(t *testing.T) {
	e := newEnv(t)
	e.o.Keep = true
	for _, name := range []string{"a", "b", "c"} {
		e.f.add(ofTask(name, 8192))
	}
	release := e.f.hold("POST", "/containers/*/stop")
	begin := time.Now()
	e.mustStart()
	if took := time.Since(begin); took > 8*time.Second {
		t.Error("took", took)
	}
	release()
	eventually(t, "stopped", func() bool { return e.f.get("a").Status == "exited" && e.f.get("c").Status == "exited" })
}

// The whole gate: what the agent starts and stops moves its limit.
func TestARunThroughTheWholeGate(t *testing.T) {
	e := newEnv(t)
	e.mustStart()
	socket := filepath.Join(e.o.Dir, agentSocket)
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true,
		Dial: func(_, _ string) (net.Conn, error) { return net.Dial("unix", socket) }}}
	post := func(path, body string) (int, string) {
		t.Helper()
		r, err := c.Post("http://docker/v1.45"+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(b)
	}
	for _, name := range []string{"db", "big"} {
		mb := map[string]int{"db": 1024, "big": 3500}[name]
		if code, b := post("/containers/create?name="+name,
			`{"Image":"x","HostConfig":{"Memory":`+strconv.Itoa(mb*mib)+`}}`); code != 201 {
			t.Fatal(code, b)
		}
	}
	if code, b := post("/containers/db/start", ""); code != 204 || e.limit() != "3072" {
		t.Fatal(code, b, e.limit())
	}
	if code, b := post("/containers/big/start", ""); code != 403 || !strings.Contains(b, "optio: ") || e.limit() != "3072" {
		t.Error(code, b, e.limit())
	}
	m := e.run("status", "--dir", e.o.Dir)
	if m["agentMb"] != 3072.0 || len(m["containers"].([]any)) != 1 {
		t.Error(m)
	}
	e.f.stop("db") // not through the gate
	eventually(t, "the share is free", func() bool { return e.limit() == "4096" })
	if m := e.run("end", "--record", e.o.Record, "--grace-s", "0", "--limit-s", "10"); !slices.Equal(ended(m), []string{"big", "db"}) {
		t.Error(m)
	}
}
