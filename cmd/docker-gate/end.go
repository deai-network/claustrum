// end.go: the end of a task's containers, by the record alone.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// End ends "serve" first, stops (grace, all at once) and removes the task's
// containers, removes its networks, then D and R; volumes and images stay. It
// works without a running "serve" or D. It answers an EndAnswer after limit at
// the latest, with what is left; R stays then. When Docker can't even say what
// there is, the error is "no-docker" and R stays.
func End(record string, grace, limit time.Duration) (any, error) {
	begin := time.Now()
	r, err := readRecord(record)
	if errors.Is(err, fs.ErrNotExist) {
		return EndAnswer{Ended: []string{}, Left: []string{}}, nil
	}
	if err != nil {
		return nil, err
	}
	// The answer has to be out before the limit is over.
	ctx, cancel := context.WithDeadline(context.Background(), begin.Add(limit-limit/10))
	defer cancel()
	endGate(ctx, r.Dir)
	left, _ := ctx.Deadline()
	// a grace that would take the whole time leaves none to remove in
	grace = max(0, min(grace, time.Until(left)-2*time.Second))

	sweep := &sweep{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		sweep.run(ctx, NewDocker(r.Upstream), r.Label, grace)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	ended, remaining, listed, clean := sweep.result()
	if !listed {
		return nil, &Failure{Code: "no-docker", Text: "Docker does not say which containers there are: " + sweep.failure()}
	}
	if clean {
		removeDir(r.Dir)
		if err := os.Remove(record); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	} else if len(remaining) == 0 {
		remaining = []string{"networks of optio.task=" + r.Label}
	}
	return EndAnswer{Ended: ended, Left: remaining}, nil
}

func readRecord(path string) (gateRecord, error) {
	var r gateRecord
	b, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil || r.V != 1 || r.Dir == "" || r.Label == "" || r.Upstream == "" {
		return r, errors.New("not a record of a gate: " + path)
	}
	return r, nil
}

// sweep removes what the label names, and can be asked how far it is.
type sweep struct {
	mu     sync.Mutex
	found  map[string]string // id -> name, everything ever listed
	there  map[string]bool   // id -> still there at the last list
	listed bool
	clean  bool // nothing is left, networks included
	err    error
}

func (s *sweep) result() (ended, left []string, listed, clean bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ended, left = []string{}, []string{}
	for id, name := range s.found {
		if s.there[id] {
			left = append(left, name)
		} else {
			ended = append(ended, name)
		}
	}
	slices.Sort(ended)
	slices.Sort(left)
	return ended, left, s.listed, s.clean
}

func (s *sweep) failure() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		return "no answer in time"
	}
	return s.err.Error()
}

func (s *sweep) list(ctx context.Context, d Docker, label string) ([]Container, error) {
	all, err := d.Of(ctx, label)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.err = err
		return nil, err
	}
	if s.found == nil {
		s.found = map[string]string{}
	}
	s.there, s.listed = map[string]bool{}, true
	for _, c := range all {
		s.found[c.ID], s.there[c.ID] = c.Name, true
	}
	return all, nil
}

// run repeats until nothing is left or ctx ends. What a single call answers is
// not believed: the next list says what is there.
func (s *sweep) run(ctx context.Context, d Docker, label string, grace time.Duration) {
	all, err := s.list(ctx, d, label)
	for ctx.Err() == nil {
		if err == nil {
			var wg sync.WaitGroup
			for _, c := range all {
				wg.Add(1)
				go func(c Container) {
					defer wg.Done()
					if grace > 0 && holds(c.Status) {
						d.Stop(ctx, c.ID, grace)
					}
					d.Remove(ctx, c.ID)
				}(c)
			}
			wg.Wait()
			grace = 0
			netErr := d.RemoveNetworks(ctx, label)
			if all, err = s.list(ctx, d, label); err == nil && len(all) == 0 && netErr == nil {
				s.mu.Lock()
				s.clean = true
				s.mu.Unlock()
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
		if err != nil {
			all, err = s.list(ctx, d, label)
		}
	}
}

// checkDir refuses a folder that is a symlink, no folder, or somebody else's.
func checkDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || int(st.Uid) != os.Getuid() {
		return &Failure{Code: "dir-refused", Text: dir + " is not a folder of this user"}
	}
	return nil
}

// removeDir removes what a gate puts into its folder, and the folder if that
// was all.
func removeDir(dir string) {
	if checkDir(dir) != nil {
		return
	}
	for _, name := range []string{agentSocket, controlSocket, pidFile, logFile} {
		os.Remove(filepath.Join(dir, name))
	}
	os.Remove(dir)
}

// endGate ends the gate that runs in dir, if one does: asked over its control
// socket, and when it does not answer, by the pid it noted.
func endGate(ctx context.Context, dir string) {
	if checkDir(dir) != nil {
		return
	}
	wait := 2 * time.Second
	if d, ok := ctx.Deadline(); ok {
		wait = max(100*time.Millisecond, min(wait, time.Until(d)/3))
	}
	// the pid is read before the gate can be gone
	p := gateProcess(dir)
	answered := false
	if _, c, err := ask(dir, controlRequest{Cmd: "stop"}, wait); err == nil {
		_, err = io.Copy(io.Discard, c) // ends when the process does
		c.Close()
		answered = err == nil
	}
	if p == nil {
		return
	}
	// Its sockets go with it: nothing new may be made before it has gone.
	if answered && waitGone(p.Pid) {
		return
	}
	p.Signal(syscall.SIGKILL)
	waitGone(p.Pid)
}

// waitGone waits a second at most for the process to end.
func waitGone(pid int) bool {
	for range 100 {
		if cmdline(pid) == nil {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// gateProcess is the process that D/pid names, if it is a docker-gate and its
// command line names this folder; else nil. The handle is taken before the
// checks, so that it stays the checked process.
func gateProcess(dir string) *os.Process {
	b, err := os.ReadFile(filepath.Join(dir, pidFile))
	if err != nil {
		return nil
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 || pid == os.Getpid() {
		return nil
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return nil
	}
	exe, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
	if err != nil || filepath.Base(strings.TrimSuffix(exe, " (deleted)")) != "docker-gate" {
		return nil
	}
	words := cmdline(pid)
	for i, w := range words {
		if w == "--dir" && i+1 < len(words) && words[i+1] == dir {
			return p
		}
	}
	return nil
}

// cmdline is nil for a process that is gone (or only waits to be collected).
func cmdline(pid int) []string {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil || len(b) == 0 {
		return nil
	}
	var words []string
	for _, w := range bytes.Split(bytes.TrimSuffix(b, []byte{0}), []byte{0}) {
		words = append(words, string(w))
	}
	return words
}
