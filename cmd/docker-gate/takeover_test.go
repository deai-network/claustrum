package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func both(e *env) []string {
	return []string{e.f.get("db").Status, e.f.get("big").Status}
}

func TestStartKeepsWhatRunsAndCountsIt(t *testing.T) {
	e := newEnv(t)
	e.f.add(ofTask("db", 1024))
	e.f.add(ofTask("big", 2048))
	m := e.mustStart()
	if len(ended(m)) != 0 || !slices.Equal(both(e), []string{"running", "running"}) {
		t.Error(m, both(e))
	}
	s := e.run("status", "--dir", e.o.Dir)
	if s["agentMb"] != 1024.0 || len(s["containers"].([]any)) != 2 || e.limit() != "1024" {
		t.Error(s, e.limit())
	}
}

// Nothing is stopped and no limit is touched when what runs can't be taken over.
func TestStartFailsWhenTheContainersHoldTooMuch(t *testing.T) {
	for _, c := range []struct {
		name    string
		db, big int
		use     string // the usage command
		code    string
		named   []string
	}{
		{"too much", 1024, 2900, "echo 0 0", "containers-hold", []string{"big", "db"}},
		{"no limit", 1024, 0, "echo 0 0", "containers-hold", []string{"big"}},
		{"both", 8192, 0, "echo 0 0", "containers-hold", []string{"big", "db"}},
		{"the programs' use", 1024, 1024, "echo 3145728000 0", "containers-hold", []string{"big", "db"}},
		{"use unknown", 1024, 1024, "exit 1", "use-unknown", nil},
	} {
		e := newEnv(t)
		e.o.UsageCmd = c.use
		e.f.add(ofTask("db", c.db))
		e.f.add(ofTask("big", c.big))
		m := e.start()
		if m["ok"] != false || m["error"] != c.code {
			t.Error(c.name, m)
		}
		var named []string
		list, _ := m["containers"].([]any)
		for _, v := range list {
			named = append(named, v.(string))
			if !strings.Contains(m["text"].(string), v.(string)) {
				t.Error(c.name, m["text"])
			}
		}
		if !slices.Equal(named, c.named) {
			t.Error(c.name, "named", named)
		}
		if !slices.Equal(both(e), []string{"running", "running"}) || e.limit() != "" {
			t.Error(c.name, both(e), "limit", e.limit())
		}
		if _, err := os.Stat(filepath.Join(e.o.Dir, agentSocket)); err == nil {
			t.Error(c.name, "a socket is left")
		}
		if !exists(e.o.Record) {
			t.Error(c.name, "no record")
		}
	}
}

// The task's image builder is not the agent's: a start without --keep removes it.
func TestStartRemovesALeftBuilderAndNothingElse(t *testing.T) {
	for _, keep := range []bool{false, true} {
		for _, only := range []bool{false, true} {
			e := newEnv(t)
			if only {
				e = countEnv(t)
			}
			e.o.Keep = keep
			e.f.add(ofTask("db", 1024))
			e.f.add(ofTask(vContainer, 512))
			e.f.addVolume(vVolume)
			m := e.mustStart()
			want := []string{vContainer}
			status, volume := "", ""
			if keep {
				want, status, volume = nil, "running", vVolume
			}
			if !slices.Equal(ended(m), want) || e.f.get(vContainer).Status != status || e.f.volumeNames() != volume ||
				e.f.get("db").Status != "running" {
				t.Error(keep, only, m, e.f.get(vContainer).Status, e.f.volumeNames(), e.f.get("db").Status)
			}
		}
	}
}
