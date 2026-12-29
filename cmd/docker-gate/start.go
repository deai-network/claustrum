// start.go: "start" removes the image builder that an earlier run left and runs
// "serve"; "serve" is the running gate. The task's containers, networks and
// volumes are never ended by a start: the gate takes them over and counts them.

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// StartOptions are the flags of "start", and of "serve", which "start" runs as
// its own program with serveArgs(o).
type StartOptions struct {
	Record   string // R: the file that says what to clean up (gateRecord)
	Dir      string // D: the gate's folder
	Label    string // the value of the label optio.task
	Upstream string // Docker's real socket
	// CountOnly: the gate has no budget; BudgetMB, Builds, LimitCmd and
	// UsageCmd are not given
	CountOnly bool
	BudgetMB  int
	Builds    string // "refuse" or "count-not"
	LimitCmd  string
	UsageCmd  string
	// Keep leaves an earlier run's image builder and buildx's folder for it,
	// for a gate that is started again while its task runs. The task's
	// containers are left with or without it.
	Keep bool
	// IdleEvery is how often the builder is looked at; 0: idleLookEvery. For
	// tests only.
	IdleEvery time.Duration
	// Maps and Same are the view of the machine that the agent has (View), and
	// Hide what it doesn't show of them; without them no path is judged.
	Maps []Mapping
	Same []string
	Hide []string
	// BuildxKeepDir: B exists already and is mounted elsewhere. It is emptied
	// where it would be removed or made anew, and stays.
	BuildxKeepDir bool
}

// What lies in D.
const (
	// the agent's Docker socket, alone in a folder of its own: the agent's sandbox
	// opens that folder, and its rule holds for this very folder, so a gate
	// started anew binds only the socket anew
	agentDir      = "a"
	agentSocket   = agentDir + "/d"
	controlSocket = "c"   // see control.go
	pidFile       = "pid" // serve's pid
	logFile       = "log" // starts, ends and errors only
)

// gateRecord is the content of R, written by "start" before anything else and
// removed by "end" once nothing is left.
type gateRecord struct {
	V        int    `json:"v"` // 1
	Dir      string `json:"dir"`
	Label    string `json:"label"`
	Upstream string `json:"upstream"`
	Program  string `json:"program"` // path of the binary
	// what a gate started again by the record, "stop" and "end" need; absent
	// without the options
	View          *View `json:"view,omitempty"`
	BuildxKeepDir bool  `json:"buildxKeepDir,omitempty"`
}

const (
	clearWait = 15 * time.Second // for what an earlier run left, and for "stop"
	// of clearWait, for what lies on another Docker than this start's
	earlierWait = 5 * time.Second
	readyWait   = 10 * time.Second // for serve to answer
)

// Start answers a StartAnswer; Ended names the image builder if one was removed.
// Errors: no-docker, dir-refused, limit-failed, not-ready, and with a budget
// containers-hold (with "containers", their names, and "containersMb") and
// use-unknown, when what runs can't be taken over: nothing is stopped then.
//
// A gate process that is still there is ended, since its sockets are taken over.
func Start(o StartOptions) (any, error) {
	// serve runs in /
	for _, p := range []*string{&o.Record, &o.Dir, &o.Upstream} {
		abs, err := filepath.Abs(*p)
		if err != nil {
			return nil, err
		}
		*p = abs
	}
	defer lockRecord(o.Record, lockWait)()
	program, err := os.Executable()
	if err != nil {
		return nil, err
	}
	earlier, earlierErr := readRecord(o.Record)
	// An earlier run on another Docker: its record is kept beside R, for what
	// it has there.
	moved := earlierErr == nil && earlier.Upstream != o.Upstream
	// A gate started again while its task runs judges as the one before.
	if o.Keep && earlierErr == nil {
		if o.view() == nil && earlier.View != nil {
			o.Maps, o.Same, o.Hide = earlier.View.Maps, earlier.View.Same, earlier.View.Hide
		}
		o.BuildxKeepDir = o.BuildxKeepDir || earlier.BuildxKeepDir
	}
	if o.BuildxKeepDir {
		if err := checkDir(buildxDir(o.Dir)); err != nil {
			return nil, &Failure{Code: "dir-refused", Text: "the builder's folder can't be kept: " + err.Error()}
		}
	}
	record := gateRecord{V: 1, Dir: o.Dir, Label: o.Label, Upstream: o.Upstream, Program: program,
		View: o.view(), BuildxKeepDir: o.BuildxKeepDir}
	if !moved {
		if err := writeRecord(o.Record, record); err != nil {
			return nil, err
		}
	}
	if err := makeDir(o.Dir); err != nil {
		return nil, err
	}
	if err := makeDir(filepath.Join(o.Dir, agentDir)); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), clearWait)
	defer cancel()
	if earlierErr == nil && earlier.Dir != o.Dir {
		endGate(ctx, earlier.Dir)
		removeDir(earlier.Dir)
		if !o.Keep {
			clearBuildxDir(earlier.Dir, earlier.BuildxKeepDir)
		}
	}
	endGate(ctx, o.Dir)

	ended := []string{}
	if moved {
		if err := writeRecord(earlierPath(o.Record, earlier), earlier); err != nil {
			return nil, err
		}
	}
	if !o.Keep {
		some, stop := context.WithTimeout(ctx, earlierWait)
		old := removeEarlierBuilders(some, o.Record)
		stop()
		ended = append(ended, old.ended...)
		noteInLog(o.Dir, old.failures...)
	} else {
		for _, path := range earlierRecords(o.Record) {
			if r, err := readRecord(path); err == nil {
				noteInLog(o.Dir, "what an earlier run left at "+r.Upstream+" stays until its end")
			}
		}
	}
	if moved {
		if err := writeRecord(o.Record, record); err != nil {
			return nil, err
		}
	}
	// back on the Docker of an earlier run: R says it all again
	os.Remove(earlierPath(o.Record, record))

	docker := NewDocker(o.Upstream)
	all, err := docker.Of(ctx, o.Label)
	if err != nil {
		return nil, &Failure{Code: "no-docker", Text: err.Error()}
	}
	if !o.Keep {
		removed, left := removeBuilder(ctx, docker, o.Label)
		ended = append(ended, removed...)
		for _, l := range left {
			noteInLog(o.Dir, "could not remove "+l)
		}
	}
	answer := StartAnswer{Socket: filepath.Join(o.Dir, agentSocket), Ended: ended}
	answer.Remount = holdingSocket(all, answer.Socket)
	// A gate that only counts gives the task no builder: Docker's own serves.
	// Without B there is none either, and the gate starts all the same.
	if o.CountOnly {
		if !o.Keep {
			if err := clearBuildxDir(o.Dir, o.BuildxKeepDir); err != nil {
				noteInLog(o.Dir, "could not remove the builder's folder: "+err.Error())
			}
		}
	} else if err := makeBuildxDir(o.Dir, o.Keep, o.BuildxKeepDir); err != nil {
		noteInLog(o.Dir, "no folder for the image builder: "+err.Error())
	} else {
		answer.Builder, answer.BuildxConfig = builderName(o.Label), buildxDir(o.Dir)
	}
	if err := spawn(program, o); err != nil {
		return nil, err
	}
	return answer, nil
}

// view is nil where no path is to be judged.
func (o StartOptions) view() *View {
	if len(o.Maps) == 0 && len(o.Same) == 0 {
		return nil
	}
	return &View{Maps: o.Maps, Same: o.Same, Hide: o.Hide}
}

// holdingSocket names those of the running containers that have the socket
// itself mounted. A socket is made anew at every start, so until they are
// restarted they hold the earlier one. One that mounts its folder sees the new.
func holdingSocket(all []Container, socket string) []string {
	names := []string{}
	for _, c := range all {
		if holdsShare(c.Status) && slices.ContainsFunc(c.Sources, func(s string) bool {
			return filepath.Clean(s) == socket
		}) {
			names = append(names, c.Name)
		}
	}
	slices.Sort(names)
	return names
}

// makeDir makes D, or takes the one that is there if it is this user's.
func makeDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return &Failure{Code: "dir-refused", Text: err.Error()}
	}
	if err := checkDir(dir); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return &Failure{Code: "dir-refused", Text: err.Error()}
	}
	return nil
}

// noteInLog adds lines to D/log, for what "start" itself has to say.
func noteInLog(dir string, lines ...string) {
	if len(lines) == 0 {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, logFile), os.O_WRONLY|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	for _, line := range lines {
		log.New(f, "", log.LstdFlags).Print(line)
	}
}

func writeRecord(path string, r gateRecord) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp := path + "." + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// spawn starts serve in a session of its own and waits until it answers.
// Nothing of the caller's stays open in it.
func spawn(program string, o StartOptions) error {
	out, err := os.OpenFile(filepath.Join(o.Dir, logFile), os.O_RDWR|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	before, err := out.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	// what this process was given beyond the three standard ones is not passed on
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return err
	}
	for _, e := range fds {
		if fd, err := strconv.Atoi(e.Name()); err == nil && fd > 2 {
			syscall.CloseOnExec(fd)
		}
	}
	cmd := exec.Command(program, serveArgs(o)...)
	cmd.Dir = "/"
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "HOME=") })
	cmd.Stdout, cmd.Stderr = out, out // Stdin nil: /dev/null
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return &Failure{Code: "not-ready", Text: err.Error()}
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()

	for end := time.Now().Add(readyWait); time.Now().Before(end); {
		if _, c, err := ask(o.Dir, controlRequest{Cmd: "status"}, time.Second); err == nil {
			c.Close()
			return nil
		}
		select {
		case <-exited:
			return serveFailure(out, before)
		case <-time.After(20 * time.Millisecond):
		}
	}
	cmd.Process.Kill()
	<-exited
	return &Failure{Code: "not-ready", Text: "the gate did not answer in " + readyWait.String()}
}

// serveFailure reads the answer line that serve wrote into the log.
func serveFailure(out *os.File, from int64) error {
	f := &Failure{Code: "not-ready", Text: "the gate ended at its start; see its log"}
	lines := bufio.NewScanner(io.NewSectionReader(out, from, 1<<20))
	for lines.Scan() {
		var a struct {
			Error, Text  string
			Containers   []string
			ContainersMB int
		}
		if bytes.HasPrefix(lines.Bytes(), []byte(`{"ok":false`)) && json.Unmarshal(lines.Bytes(), &a) == nil &&
			(a.Error == "no-docker" || a.Error == "limit-failed" || a.Error == "dir-refused" ||
				a.Error == containersHold || a.Error == useUnknown) {
			f.Code, f.Text = a.Error, a.Text
			if a.Containers != nil {
				f.Extra = map[string]any{"containers": a.Containers, "containersMb": a.ContainersMB}
			}
		}
	}
	return f
}

// Serve counts what runs, which sets the agent's limit (the whole budget less
// what runs), and only then listens on D/a/d and D/c, until it is told to end.
// It fails with "no-docker" or "limit-failed", and when what runs does not fit
// with "containers-hold" or "use-unknown": nothing is stopped. A gate that only
// counts sets no limit. When it returns nil, main prints {"ok":true}.
func Serve(o StartOptions) error {
	for _, dir := range []string{o.Dir, filepath.Join(o.Dir, agentDir)} {
		if err := checkDir(dir); err != nil {
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	notes := &Notes{}
	agent := filepath.Join(o.Dir, agentSocket)
	g := &Gate{Docker: NewDocker(o.Upstream), Label: o.Label, Upstream: o.Upstream, Own: agent, Builds: o.Builds, Notes: notes, View: o.view()}
	if !o.CountOnly {
		g.Ledger = NewLedger(o.BudgetMB, NewLimiter(o.LimitCmd, o.UsageCmd, notes))
		g.Ledger.builder = builderContainer(o.Label)
	}
	pid := filepath.Join(o.Dir, pidFile)
	os.Remove(pid)
	if err := os.WriteFile(pid, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return err
	}
	// count before anybody can ask for a share
	events, err := g.connect(ctx, func() error {
		// the limiter notes every limit it could not set
		for _, n := range notes.Since(0) {
			if n.Kind == "limit-failed" {
				return &Failure{Code: "limit-failed", Text: "the agent's limit could not be set to " + strconv.Itoa(n.MB) + " MB"}
			}
		}
		return nil
	})
	var f *Failure
	switch {
	case errors.As(err, &f):
		return f
	case err != nil:
		return &Failure{Code: "no-docker", Text: err.Error()}
	}
	listen := func(path string) (net.Listener, error) {
		os.Remove(path)
		l, err := net.Listen("unix", path)
		if err == nil {
			err = os.Chmod(path, 0o600)
		}
		return l, err
	}
	docker, err := listen(agent)
	if err != nil {
		return err
	}
	// The socket's name stays when the gate ends: a container that mounted it
	// and is started meanwhile would make Docker put a folder there.
	docker.(*net.UnixListener).SetUnlinkOnClose(false)
	defer docker.Close()
	control, err := listen(filepath.Join(o.Dir, controlSocket))
	if err != nil {
		return err
	}
	defer control.Close()

	server := &http.Server{Handler: g}
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(docker) }()
	go serveControl(control, g, cancel)
	if o.CountOnly {
		log.Print("started, counting only")
	} else {
		log.Printf("started, budget %d MB", o.BudgetMB)
	}
	watched := make(chan struct{})
	go func() { defer close(watched); g.watch(ctx, events) }()
	if !o.CountOnly {
		go g.stopIdleBuilder(ctx, o.IdleEvery)
	}

	select {
	case <-ctx.Done():
		err = nil
	case err = <-failed:
		cancel()
	}
	server.Close()
	select {
	case <-watched:
	case <-time.After(time.Second):
	}
	log.Print("ended")
	return err
}
