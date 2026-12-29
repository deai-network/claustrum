// oom.go: what a kill for lack of memory in a container is told with.
//
// Docker's "oom" event says nothing of whose limit it was: it comes too when a
// group inside the container reaches its own limit, or the computer runs out.
// The container's group tells, where the gate can read it: memory.events counts
// the kills of everything below ("oom_kill"), memory.events.local how often the
// container's own limit was reached ("oom"). Where it can't be read (another
// machine or namespace, cgroup v1, a container that is gone) neither is said.

package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Where the processes and the groups are read (a test's own).
var (
	procRoot   = "/proc"
	cgroupRoot = "/sys/fs/cgroup"
)

// oomSeen is what was told of one container's kills.
type oomSeen struct {
	told   time.Time // the last notice; zero: none yet
	missed bool      // an event since, within oomEvery: told when that is over
	kills  int       // the counters as the last notice, or the gate's start, read them
	own    int
	name   string
	mb     int
}

func (g *Gate) seenOOM(id string) *oomSeen {
	if g.ooms == nil {
		g.ooms = map[string]*oomSeen{}
	}
	s := g.ooms[id]
	if s == nil {
		s = &oomSeen{}
		g.ooms[id] = s
	}
	return s
}

// oom takes one "oom" event: one notice per container and oomEvery.
func (g *Gate) oom(ctx context.Context, e Event) {
	s := g.seenOOM(e.ID)
	s.name = e.Name
	if !s.told.IsZero() && time.Since(s.told) < oomEvery {
		s.missed = true
		return
	}
	g.noteOOM(ctx, e.ID, s)
}

// missedOOMs tells the events that came within oomEvery, once it is over.
func (g *Gate) missedOOMs(ctx context.Context) {
	for id, s := range g.ooms {
		if s.missed && time.Since(s.told) >= oomEvery {
			g.noteOOM(ctx, id, s)
		}
	}
}

func (g *Gate) noteOOM(ctx context.Context, id string, s *oomSeen) {
	ctx, cancel := context.WithTimeout(ctx, dockerWait)
	defer cancel()
	s.missed = false
	note := Note{Kind: "container-oom", ID: id}
	c, err := g.Docker.Inspect(ctx, id)
	if err == nil && c != nil {
		s.name, s.mb = c.Name, c.MemoryMB
		if kills, own, ok := oomCounts(c.Pid, id); ok {
			if kills < s.kills || own < s.own { // a group made anew
				s.kills, s.own = 0, 0
			}
			note.Kills = kills - s.kills
			if note.Kills == 0 && !s.told.IsZero() {
				return // told with the notice before
			}
			switch {
			case own > s.own:
				note.Limit = "own"
			case note.Kills > 0:
				note.Limit = "below"
			}
			s.kills, s.own = kills, own
		}
	}
	s.told = time.Now()
	note.Name, note.MB = s.name, s.mb
	g.Notes.add(note)
}

// oomBaselines reads the counters of what runs, so that a kill from before the
// gate is not counted as a new one. What can't be read is left at zero.
func (g *Gate) oomBaselines(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, dockerWait)
	defer cancel()
	all, err := g.Docker.Of(ctx, g.Label)
	if err != nil {
		return
	}
	for _, c := range all {
		if kills, own, ok := oomCounts(c.Pid, c.ID); ok {
			s := g.seenOOM(c.ID)
			s.kills, s.own = kills, own
		}
	}
}

// oomCounts reads the counters of the group of the container id, found through
// its first process pid. ok is false where they can't be read, or pid is not
// that container's here.
func oomCounts(pid int, id string) (kills, own int, ok bool) {
	if pid <= 0 {
		return 0, 0, false
	}
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		group, v2 := strings.CutPrefix(line, "0::")
		if !v2 || !strings.Contains(group, id) {
			continue
		}
		dir := filepath.Join(cgroupRoot, group)
		kills, ok = counter(filepath.Join(dir, "memory.events"), "oom_kill")
		own, v2 = counter(filepath.Join(dir, "memory.events.local"), "oom")
		return kills, own, ok && v2
	}
	return 0, 0, false
}

func counter(file, key string) (int, bool) {
	b, err := os.ReadFile(file)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if value, found := strings.CutPrefix(line, key+" "); found {
			n, err := strconv.Atoi(value)
			return n, err == nil
		}
	}
	return 0, false
}
