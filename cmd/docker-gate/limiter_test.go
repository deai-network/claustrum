package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTheLimitCommandGetsTheMB(t *testing.T) {
	out := filepath.Join(t.TempDir(), "limit")
	n := &Notes{}
	if err := NewLimiter(`echo "$1" > `+out, "true", n).SetAgentMB(1234); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(out); string(b) != "1234\n" {
		t.Fatalf("got %q", b)
	}
	if len(n.Since(0)) != 0 {
		t.Fatal("a notice")
	}
}

func TestAFailedLimitCommandAddsANotice(t *testing.T) {
	n := &Notes{}
	if err := NewLimiter("exit 3", "true", n).SetAgentMB(512); err == nil {
		t.Fatal("no error")
	}
	got := n.Since(0)
	if len(got) != 1 || got[0].Kind != "limit-failed" || got[0].MB != 512 {
		t.Fatalf("notices %+v", got)
	}
}

func TestUse(t *testing.T) {
	for _, c := range []struct {
		cmd  string
		want int
		ok   bool
	}{
		{"echo 3145728 1048576", 2, true},
		{"echo 3145729 1048576", 3, true}, // rounded up
		{"echo 100 200", 0, true},
		{"true", 0, true},
		{"exit 1", 0, false},
		{"echo 100; exit 1", 0, false},
		{"echo 100", 0, false},
		{"echo a b", 0, false},
		{"echo -5 0", 0, false},
	} {
		got, err := NewLimiter("true", c.cmd, &Notes{}).UseMB()
		if got != c.want || (err == nil) != c.ok {
			t.Errorf("%q: %d, %v", c.cmd, got, err)
		}
	}
}

func TestACommandThatHangsIsEnded(t *testing.T) {
	old := commandLimit
	commandLimit = 200 * time.Millisecond
	defer func() { commandLimit = old }()
	l := NewLimiter("sleep 5; true", "sleep 5; true", &Notes{})
	start := time.Now()
	if err := l.SetAgentMB(1); err == nil {
		t.Error("set: no error")
	}
	if _, err := l.UseMB(); err == nil {
		t.Error("use: no error")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v", d)
	}
}
