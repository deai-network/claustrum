package main

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// controlled serves a gate's control socket in a new folder.
func controlled(t *testing.T, g *Gate) (dir string) {
	t.Helper()
	dir = shortDir(t)
	l, err := net.Listen("unix", filepath.Join(dir, controlSocket))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go serveControl(l, g, func() {})
	return dir
}

func line(v any, err error) string {
	s := answerLine(v, err)
	return string(s[:len(s)-1])
}

func TestStatusSince(t *testing.T) {
	g := newGate(newFakeDocker(t), &fakeLimiter{}, 8192)
	if err := g.Ledger.Seen(g.Ledger.Turn(), Held{ID: "1", Name: "db", MB: 1024, State: "running"}, true); err != nil {
		t.Fatal(err)
	}
	g.Notes.Add("container-oom", "db", 1024)
	g.Notes.Add("build-uncounted", "", 0)
	dir := controlled(t, g)
	want := `{"ok":true,"budgetMb":8192,"agentMb":7168,"containers":[{"name":"db","mb":1024,"state":"running"}],` +
		`"notices":[{"n":2,"kind":"build-uncounted","name":"","mb":0}]}`
	if got := line(Status(dir, 1)); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	var all StatusAnswer
	json.Unmarshal([]byte(line(Status(dir, 0))), &all)
	if len(all.Notices) != 2 {
		t.Errorf("notices %v", all.Notices)
	}
}

func TestStatusOfNothingHasEmptyLists(t *testing.T) {
	dir := controlled(t, newGate(newFakeDocker(t), &fakeLimiter{}, 512))
	if got := line(Status(dir, 0)); got != `{"ok":true,"budgetMb":512,"agentMb":512,"containers":[],"notices":[]}` {
		t.Error(got)
	}
}

func TestSetBudgetThroughTheSocket(t *testing.T) {
	l := &fakeLimiter{}
	g := newGate(newFakeDocker(t), l, 4096)
	g.Ledger.Seen(g.Ledger.Turn(), Held{ID: "1", Name: "db", MB: 1024, State: "running"}, true)
	dir := controlled(t, g)
	if got := line(SetBudget(dir, 2048, false)); got != `{"ok":true,"agentMb":1024}` || l.agentMB() != 1024 {
		t.Error(got, l.agentMB())
	}
	_, err := SetBudget(dir, 1279, false)
	var f *Failure
	if !errors.As(err, &f) || f.Code != "held" || f.Text == "" || line(f.Extra, nil) != `{"ok":true,"containersMb":1024}` {
		t.Error(line(nil, err))
	}
	l.change(func(l *fakeLimiter) { l.setErr = errors.New("no") })
	_, err = SetBudget(dir, 8192, false)
	if !errors.As(err, &f) || f.Code != "limit-failed" {
		t.Error(line(nil, err))
	}
}

func TestNobodyToAskIsNotRunning(t *testing.T) {
	dir := shortDir(t)
	for _, err := range []error{
		func() error { _, err := Status(dir, 0); return err }(),
		func() error { _, err := SetBudget(dir, 1024, false); return err }(),
	} {
		var f *Failure
		if !errors.As(err, &f) || !slices.Equal([]string{f.Code}, []string{"not-running"}) {
			t.Error(err)
		}
	}
}

func TestAFolderThatIsNotPrivateIsNotAsked(t *testing.T) {
	g := newGate(newFakeDocker(t), &fakeLimiter{}, 4096)
	dir := controlled(t, g)
	link := filepath.Join(shortDir(t), "D")
	os.Symlink(dir, link)
	notRunning := func(d string) {
		t.Helper()
		for _, got := range []string{line(Status(d, 0)), line(SetBudget(d, 2048, false))} {
			if !strings.HasPrefix(got, `{"ok":false,"error":"not-running"`) {
				t.Error(d, got)
			}
		}
	}
	notRunning(link)
	os.Chmod(dir, 0o755)
	notRunning(dir)
}

func TestASilentConnectionHoldsUpNobody(t *testing.T) {
	dir := controlled(t, newGate(newFakeDocker(t), &fakeLimiter{}, 4096))
	silent, err := net.Dial("unix", filepath.Join(dir, controlSocket))
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	begin := time.Now()
	if _, _, err := ask(dir, controlRequest{Cmd: "status"}, time.Second); err != nil {
		t.Fatal(err)
	}
	if time.Since(begin) > 500*time.Millisecond {
		t.Error("status waited")
	}
	// and it is not held for long
	silent.SetReadDeadline(time.Now().Add(4 * time.Second))
	if _, err := silent.Read(make([]byte, 1)); err != io.EOF {
		t.Error("still open:", err)
	}
}

func TestSetBudgetThatKeepsTheUseThroughTheSocket(t *testing.T) {
	l := &fakeLimiter{}
	g := newGate(newFakeDocker(t), l, 8192)
	g.Ledger.Seen(g.Ledger.Turn(), Held{ID: "1", Name: "db", MB: 2048, State: "running"}, true)
	l.change(func(l *fakeLimiter) { l.use = 5500 })
	dir := controlled(t, g)
	// the request, as it goes over the wire
	c, err := net.Dial("unix", filepath.Join(dir, controlSocket))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(c, `{"cmd":"set-budget","budgetMb":7680,"keepUse":true}`+"\n")
	got, err := io.ReadAll(c)
	if err != nil || !strings.HasPrefix(string(got), `{"ok":false,"error":"no-room","text":"optio: `) {
		t.Error(string(got), err)
	}
	refusal := func(code string) {
		t.Helper()
		_, err := SetBudget(dir, 7680, true)
		var f *Failure
		if !errors.As(err, &f) || f.Code != code || f.Text == "" {
			t.Error(line(nil, err))
		}
	}
	refusal("no-room")
	l.change(func(l *fakeLimiter) { l.useErr = errors.New("gone") })
	refusal("use-unknown")
	if l.agentMB() != 6144 {
		t.Error(l.agentMB())
	}
	l.change(func(l *fakeLimiter) { l.useErr, l.use = nil, 3000 })
	if got := line(SetBudget(dir, 7680, true)); got != `{"ok":true,"agentMb":5632}` || l.agentMB() != 5632 {
		t.Error(got, l.agentMB())
	}
}
