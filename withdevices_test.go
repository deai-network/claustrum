package main

// Tests of "claustrum with-devices" against a fake opener. Plain files stand for
// devices: the file the program sees holds "plain", the one the fake hands out
// "opener:<path>". What may be a pattern is the opener's to check, so the fake's
// patterns lie in the test's own folder; its socket is an abstract one, as a
// path there would be too long for a socket.

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// patience only bounds a wait for an event that does not come.
const patience = 10 * time.Second

type fakeRequest struct {
	flags uint32
	path  string
}

type fakeOpener struct {
	t      *testing.T
	listen int
	sock   string
	key    secret
	lines  []string // "ro <pattern>" or "rw <pattern>"

	mu    sync.Mutex
	seen  []fakeRequest
	conns []int
	holds map[string]chan struct{}

	arrived chan string // the paths of held requests
}

func (f *fakeOpener) env() string {
	return envDevices + "=" + f.sock + "#" + hex.EncodeToString(f.key[:])
}

// hold makes requests for path wait until the returned function is called.
func (f *fakeOpener) hold(path string) (release func()) {
	ch := make(chan struct{})
	f.mu.Lock()
	f.holds[path] = ch
	f.mu.Unlock()
	return sync.OnceFunc(func() { close(ch) })
}

func (f *fakeOpener) requests() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.seen)
}

func (f *fakeOpener) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	unix.Shutdown(f.listen, unix.SHUT_RDWR)
	unix.Close(f.listen)
	for _, c := range f.conns {
		unix.Shutdown(c, unix.SHUT_RDWR)
	}
}

// drop closes the connections there are.
func (f *fakeOpener) drop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		unix.Shutdown(c, unix.SHUT_RDWR)
	}
	f.conns = nil
}

func newFakeOpener(t *testing.T, lines ...string) *fakeOpener {
	t.Helper()
	f := &fakeOpener{t: t, sock: fmt.Sprintf("@clwd-%d-%d", os.Getpid(), time.Now().UnixNano()), lines: lines,
		holds: map[string]chan struct{}{}, arrived: make(chan string, 64)}
	copy(f.key[:], "0123456789abcdef")
	var err error
	f.listen, err = unix.Socket(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Bind(f.listen, &unix.SockaddrUnix{Name: f.sock}); err != nil {
		t.Fatal(err)
	}
	if err := unix.Listen(f.listen, 64); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, _, err := unix.Accept4(f.listen, unix.SOCK_CLOEXEC)
			if err != nil {
				return
			}
			f.mu.Lock()
			f.conns = append(f.conns, c)
			f.mu.Unlock()
			go f.serve(c)
		}
	}()
	t.Cleanup(f.stop)
	return f
}

func (f *fakeOpener) serve(c int) {
	b := make([]byte, maxRequest+1)
	for {
		n, err := unix.Read(c, b)
		if err == unix.EINTR {
			continue
		}
		if err != nil || n == 0 {
			return
		}
		key, flags, path, err := decodeRequest(b[:n])
		if key != f.key {
			f.answer(c, unix.EACCES, -1, "")
			unix.Shutdown(c, unix.SHUT_RDWR)
			return
		}
		if err != nil {
			f.answer(c, unix.EINVAL, -1, "")
			continue
		}
		if flags == flagsWhich {
			f.answer(c, 0, -1, strings.Join(f.lines, "\n")+"\n")
			continue
		}
		f.mu.Lock()
		f.seen = append(f.seen, fakeRequest{flags, path})
		hold := f.holds[path]
		f.mu.Unlock()
		if hold != nil {
			f.arrived <- path
			<-hold
		}
		f.open(c, flags, path)
	}
}

func (f *fakeOpener) open(c int, flags uint32, path string) {
	switch {
	case strings.HasSuffix(path, "busy"):
		f.answer(c, unix.EBUSY, -1, "")
	case strings.HasSuffix(path, "refused"):
		f.answer(c, unix.EACCES, -1, "")
	case flags&(unix.O_CREAT|unix.O_EXCL) == unix.O_CREAT|unix.O_EXCL:
		f.answer(c, unix.EEXIST, -1, "")
	default:
		if path == "/dev/zero" {
			fd, err := unix.Open(path, int(flags)&unix.O_ACCMODE|unix.O_CLOEXEC, 0)
			if err != nil {
				f.answer(c, unix.EIO, -1, "")
				return
			}
			f.answer(c, 0, fd, "")
			unix.Close(fd)
			return
		}
		mem, err := unix.MemfdCreate("given", unix.MFD_CLOEXEC)
		if err != nil {
			f.answer(c, unix.EIO, -1, "")
			return
		}
		defer unix.Close(mem)
		unix.Write(mem, []byte("opener:"+path))
		// Opened anew: from the start, with the flags that were asked for.
		keep := int(flags) & (unix.O_ACCMODE | unix.O_APPEND | unix.O_NONBLOCK)
		fd, err := unix.Open("/proc/self/fd/"+strconv.Itoa(mem), keep|unix.O_CLOEXEC, 0)
		if err != nil {
			f.answer(c, unix.EIO, -1, "")
			return
		}
		f.answer(c, 0, fd, "")
		unix.Close(fd)
	}
}

func (f *fakeOpener) answer(c int, e syscall.Errno, fd int, text string) {
	b := binary.LittleEndian.AppendUint32(nil, uint32(e))
	var oob []byte
	if fd >= 0 {
		oob = unix.UnixRights(fd)
	}
	unix.Sendmsg(c, append(b, text...), oob, nil, unix.MSG_NOSIGNAL)
}

// bench is one test's place: a folder that stands for /dev, a fake opener for
// the patterns video* (read and write), ro* (read only) and sub/pcm?, and
// claustrum.
type bench struct {
	t    *testing.T
	bin  string
	dev  string
	work string
	f    *fakeOpener
}

func newBench(t *testing.T, bin string) *bench {
	t.Helper()
	dev, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := &bench{t: t, bin: bin, dev: dev, work: t.TempDir()}
	b.f = newFakeOpener(t, "rw "+dev+"/video*", "ro "+dev+"/ro*", "rw "+dev+"/sub/pcm?", "rw /dev/zer?")
	return b
}

// file makes a file the program can see, holding "plain".
func (b *bench) file(name string) string {
	b.t.Helper()
	p := filepath.Join(b.dev, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		b.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("plain"), 0o600); err != nil {
		b.t.Fatal(err)
	}
	return p
}

// command is `claustrum with-devices -- args...` with the fake's address.
func (b *bench) command(args ...string) *exec.Cmd {
	cmd := exec.Command(b.bin, append([]string{"with-devices", "--"}, args...)...)
	cmd.Env = append(os.Environ(), b.f.env(), "D="+b.dev, "W="+b.work, "PYTHONDONTWRITEBYTECODE=1")
	cmd.Dir = b.work
	return cmd
}

// prelude defines what the programs of these tests share.
const prelude = `
import os, sys, ctypes, errno, fcntl, signal, threading
D = os.environ["D"]; W = os.environ["W"]
libc = ctypes.CDLL(None, use_errno=True)
def say(*a): print(*a, flush=True)
def name(e): return errno.errorcode[e]
def show(p, flags=os.O_RDONLY, **kw):
    try:
        fd = os.open(p, flags, **kw)
    except OSError as e:
        return name(e.errno)
    try:
        return os.read(fd, 500).decode().replace(D, "$D")
    except OSError as e:
        return "read " + name(e.errno)
    finally:
        os.close(fd)
`

func python(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	return p
}

// py runs the script under with-devices to its end.
func (b *bench) py(script string) (string, string) {
	b.t.Helper()
	return b.finish(b.command(python(b.t), "-c", prelude+script))
}

func (b *bench) finish(cmd *exec.Cmd) (stdout, stderr string) {
	b.t.Helper()
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := startAndWait(b.t, cmd); err != nil {
		b.t.Errorf("%v\nstdout: %s\nstderr: %s", err, out.String(), errOut.String())
	}
	return out.String(), errOut.String()
}

func startAndWait(t *testing.T, cmd *exec.Cmd) error {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return waitFor(t, cmd)
}

// waitFor is cmd.Wait with a bound: it returns once the program ended and its
// output was read to the end.
func waitFor(t *testing.T, cmd *exec.Cmd) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(patience):
		cmd.Process.Kill()
		t.Fatalf("%v did not end", cmd.Args)
		return nil
	}
}

func wantLines(t *testing.T, got string, want ...string) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	for i := range max(len(lines), len(want)) {
		var g, w string
		if i < len(lines) {
			g = lines[i]
		}
		if i < len(want) {
			w = want[i]
		}
		if g != w {
			t.Errorf("line %d: got %q, want %q", i+1, g, w)
		}
	}
}

// running is a program under with-devices that talks to the test line by line.
type running struct {
	t     *testing.T
	cmd   *exec.Cmd
	in    io.WriteCloser
	lines chan string
	err   *bytes.Buffer
}

func (b *bench) start(script string) *running {
	b.t.Helper()
	return startRunning(b.t, b.command(python(b.t), "-c", prelude+script))
}

func startRunning(t *testing.T, cmd *exec.Cmd) *running {
	t.Helper()
	r := &running{t: t, cmd: cmd, lines: make(chan string, 1000), err: &bytes.Buffer{}}
	var err error
	if r.in, err = cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = r.err
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); r.in.Close() })
	go func() {
		s := bufio.NewScanner(out)
		for s.Scan() {
			r.lines <- s.Text()
		}
		close(r.lines)
	}()
	return r
}

func (r *running) line() string {
	r.t.Helper()
	select {
	case l, ok := <-r.lines:
		if !ok {
			r.t.Fatalf("the output ended; stderr: %s", r.err)
		}
		return l
	case <-time.After(patience):
		r.t.Fatalf("no line; stderr: %s", r.err)
		return ""
	}
}

func (r *running) expect(want string) {
	r.t.Helper()
	if got := r.line(); got != want {
		r.t.Fatalf("got %q, want %q", got, want)
	}
}

func (r *running) pid() int {
	r.t.Helper()
	var n int
	if _, err := fmt.Sscan(r.line(), &n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *running) say(s string) {
	r.t.Helper()
	if _, err := io.WriteString(r.in, s+"\n"); err != nil {
		r.t.Fatal(err)
	}
}

// wait reads the output to its end and returns how with-devices ended.
func (r *running) wait() syscall.WaitStatus {
	r.t.Helper()
	timeout := time.After(patience)
	for open := true; open; {
		select {
		case _, open = <-r.lines:
		case <-timeout:
			r.t.Fatal("the output did not end")
		}
	}
	waitFor(r.t, r.cmd)
	return r.cmd.ProcessState.Sys().(syscall.WaitStatus)
}

// watch returns a descriptor of a process that need not be ours.
func watch(t *testing.T, pid int) int {
	t.Helper()
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		t.Fatalf("pidfd_open %d: %v", pid, err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	return fd
}

func gone(t *testing.T, pidfd int, what string) {
	t.Helper()
	p := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}
	for {
		n, err := unix.Poll(p, int(patience/time.Millisecond))
		if err == unix.EINTR {
			continue
		}
		if err != nil || n != 1 {
			t.Fatalf("%s is still there (%d, %v)", what, n, err)
		}
		return
	}
}

func TestWithDevices(t *testing.T) {
	bin := buildBinary(t)
	for _, c := range []struct {
		name string
		test func(t *testing.T, b *bench)
	}{
		{"opens", testOpens},
		{"openat2", testOpenat2},
		{"flags", testFlags},
		{"appears", testAppears},
		{"in a sandbox", testInSandbox},
		{"threads of a static program", testStatic},
		{"side by side", testSideBySide},
		{"signals to the supervisor while it answers", testSignalsWhileAnswering},
		{"continued before it stopped", testContinuedTooEarly},
		{"signal in the middle of an open", testSignalInOpen},
		{"opener gone", testOpenerGone},
		{"connection closed by the opener", testReconnect},
		{"stopped and continued by another", testStopByAnother},
		{"the supervisor ends", testSupervisorEnds},
		{"a late continue", testLateContinue},
		{"killed while stopped", testKilledStopped},
		{"nobody answers", testNobody},
		{"inside another", testInside},
		{"deny-tcp", testWithDenyTCP},
		{"usage", testUsage},
		{"exit code and signals", testEnds},
		{"not found", testNotFound},
		{"descriptors", testDescriptors},
		{"the same as without it", testSame},
		{"left behind", testLeftBehind},
		{"signals to it", testSignals},
		{"supervisor killed", testKillSupervisor},
		{"with-devices killed", testKillParent},
		{"terminal interrupt", testCtrlC},
		{"terminal closed", testTerminalClosed},
		{"terminal stop and fg", testCtrlZ},
		{"probe", testProbe},
	} {
		t.Run(c.name, func(t *testing.T) { c.test(t, newBench(t, bin)) })
	}
}

func testOpens(t *testing.T, b *bench) {
	for _, n := range []string{"video0", "video7", "ro0", "other", "sub/pcm1", "sub/video1", "videobusy", "videorefused"} {
		b.file(n)
	}
	os.Mkdir(filepath.Join(b.dev, "by-id"), 0o700)
	os.Symlink("../video7", filepath.Join(b.dev, "by-id/cam"))
	os.Symlink(filepath.Join(b.dev, "other"), filepath.Join(b.dev, "video-link"))
	out, _ := b.py(`
say(show(D + "/video0"))
say(show(D + "/video0", os.O_RDWR))
say(show(D + "/other"))
say(show(D + "/other", os.O_RDWR))
say(show(D + "/ro0"))
say(show(D + "/ro0", os.O_RDWR))          # not allowed by the pattern: as without
say(show(D + "/sub/pcm1"))
say(show(D + "/sub/video1"))              # the pattern's own folder only
say(show(D + "/videobusy"))               # the opener's errno
say(show(D + "/videorefused"))            # the opener's "not by a pattern": as without
say(show(D + "/video9"))                  # missing
say(show(D + "/video9", os.O_WRONLY | os.O_CREAT | os.O_EXCL)[:4])
say(show(D + "/video0", os.O_CREAT | os.O_EXCL))
say(show(D + "/by-id/cam"))
say(show(D + "/video-link"))              # a matching name that is a link elsewhere
say(show(D + "/video-link", os.O_NOFOLLOW))
say(show(D + "/sub/../video0"))
os.chdir(D)
say(show("video0"))
say(show("by-id/../video0"))
d = os.open(D + "/sub", os.O_RDONLY | os.O_DIRECTORY)
say(show("pcm1", dir_fd=d))
say(show("../video0", dir_fd=d))
os.chdir("/")
say(show("video0", dir_fd=9999))
p = os.open(D + "/video0", os.O_PATH)     # not asked
say(os.readlink("/proc/self/fd/%d" % p).replace(D, "$D"))
say(show("/proc/self/fd/%d" % p))         # a known limit: as without
fd = libc.creat((D + "/video0").encode(), 0o600)
say(fd >= 0, os.readlink("/proc/self/fd/%d" % fd).startswith(D))
`)
	op := func(p string) string { return "opener:$D/" + p }
	wantLines(t, out,
		op("video0"), op("video0"), "plain", "plain", op("ro0"), "plain", op("sub/pcm1"), "plain",
		"EBUSY", "plain", "ENOENT", "read", "EEXIST", op("video7"), "plain", "ELOOP",
		op("video0"), op("video0"), op("video0"), op("sub/pcm1"), op("video0"), "EBADF",
		"$D/video0", "plain", "True False")
	for _, r := range b.f.requests() {
		if !strings.HasPrefix(r.path, b.dev+"/") || filepath.Clean(r.path) != r.path {
			t.Errorf("the opener was asked for %q", r.path)
		}
		if name := filepath.Base(r.path); name == "other" || name == "video-link" {
			t.Errorf("the opener was asked for %q, which no pattern matches", r.path)
		}
	}
}

func testOpenat2(t *testing.T, b *bench) {
	b.file("video0")
	b.file("sub/pcm1")
	os.Symlink("video0", filepath.Join(b.dev, "link"))
	out, _ := b.py(`
class How(ctypes.Structure):
    _fields_ = [("flags", ctypes.c_uint64), ("mode", ctypes.c_uint64), ("resolve", ctypes.c_uint64)]
NO_SYMLINKS, BENEATH, IN_ROOT = 4, 8, 16
d = os.open(D, os.O_RDONLY | os.O_DIRECTORY)
def two(path, resolve=0, dirfd=-100):
    how = How(os.O_CLOEXEC, 0, resolve)
    fd = libc.syscall(437, dirfd, path.encode(), ctypes.byref(how), ctypes.sizeof(how))
    if fd < 0:
        return name(ctypes.get_errno())
    try:
        return os.read(fd, 500).decode().replace(D, "$D")
    finally:
        os.close(fd)
say(two(D + "/video0"))
say(two("video0", BENEATH, d))
say(two(D + "/video0", BENEATH, d))
say(two("../" + os.path.basename(D) + "/video0", BENEATH, d))
say(two("/video0", IN_ROOT, d))
say(two("../../video0", IN_ROOT, d))
say(two("link", 0, d))
say(two("link", NO_SYMLINKS, d))
`)
	op := "opener:$D/video0"
	wantLines(t, out, op, op, "EXDEV", "EXDEV", op, op, op, "ELOOP")
}

func testFlags(t *testing.T, b *bench) {
	video := b.file("video0")
	out, _ := b.py(`
def raw(flags):
    fd = libc.open((D + "/video0").encode(), flags)
    fl = fcntl.fcntl(fd, fcntl.F_GETFL)
    say(bool(fcntl.fcntl(fd, fcntl.F_GETFD) & fcntl.FD_CLOEXEC), bool(fl & os.O_NONBLOCK), bool(fl & os.O_APPEND), fl & os.O_ACCMODE)
    os.close(fd)
raw(os.O_RDONLY)
raw(os.O_RDWR | os.O_CLOEXEC)
raw(os.O_WRONLY | os.O_NONBLOCK | os.O_APPEND)
show(D + "/video0", os.O_RDWR | os.O_CREAT)
show(D + "/video0", os.O_WRONLY | os.O_TRUNC)
# no descriptor left: what the call would say
import resource
hard = resource.getrlimit(resource.RLIMIT_NOFILE)[1]
resource.setrlimit(resource.RLIMIT_NOFILE, (3, hard))
r = libc.open((D + "/video0").encode(), 0)
say(r, name(ctypes.get_errno()))
os.close(0) # room for one, and its number is 0
fd = os.open(D + "/video0", os.O_RDONLY)
say(fd, os.read(fd, 500).decode().replace(D, "$D"))
`)
	wantLines(t, out, "False False False 0", "True False False 2", "False True True 1", "-1 EMFILE", "0 opener:$D/video0")
	var asked []uint32
	for _, r := range b.f.requests() {
		if r.path == video {
			asked = append(asked, r.flags&(unix.O_ACCMODE|unix.O_NONBLOCK|unix.O_APPEND|unix.O_CREAT|unix.O_TRUNC))
		}
	}
	want := []uint32{unix.O_RDONLY, unix.O_RDWR, unix.O_WRONLY | unix.O_NONBLOCK | unix.O_APPEND,
		unix.O_RDWR | unix.O_CREAT, unix.O_WRONLY | unix.O_TRUNC, unix.O_RDONLY, unix.O_RDONLY}
	if !slices.Equal(asked, want) {
		t.Errorf("flags asked: %#o, want %#o", asked, want)
	}
}

func testAppears(t *testing.T, b *bench) {
	r := b.start(`
for line in sys.stdin:
    say(show(D + "/" + line.strip()))
`)
	r.say("video3")
	r.expect("ENOENT")
	p := b.file("video3")
	r.say("video3")
	r.expect("opener:" + strings.Replace(p, b.dev, "$D", 1))
	os.Remove(p)
	b.file("video3")
	r.say("video3")
	r.expect("opener:$D/video3")
	b.file("sub/pcm0") // the folder was not there either
	r.say("sub/pcm0")
	r.expect("opener:$D/sub/pcm0")
	r.in.Close()
	if st := r.wait(); st.ExitStatus() != 0 {
		t.Errorf("exit %d: %s", st.ExitStatus(), r.err)
	}
}

// With Landlock around it, as in a real session: without the opener's
// descriptor the program could not open the file at all.
func testInSandbox(t *testing.T, b *bench) {
	requireLandlock(t)
	b.file("video0")
	b.file("other")
	py := python(t)
	script := prelude + `
say(show(D + "/video0"), show(D + "/video0", os.O_RDWR))
say(show(D + "/other"))
try:
    os.listdir(D)
except OSError as e:
    say(name(e.errno))
`
	args := []string{"--best-effort", "--ro", "/proc", "--ro", "/etc", "--rw", "/dev/null", "--rw", b.work,
		"--rox", "/usr", "--rox", filepath.Dir(b.bin), "--", "/usr/bin/env", b.f.env(), "D=" + b.dev, "W=" + b.work}
	with := exec.Command(b.bin, append(slices.Clone(args), b.bin, "with-devices", "--", py, "-B", "-c", script)...)
	without := exec.Command(b.bin, append(slices.Clone(args), py, "-B", "-c", script)...)
	out, errOut := b.finish(with)
	if errOut != "" {
		t.Errorf("stderr: %q", errOut)
	}
	wantLines(t, out, "opener:$D/video0 opener:$D/video0", "EACCES", "EACCES")
	out, _ = b.finish(without)
	wantLines(t, out, "EACCES EACCES", "EACCES", "EACCES")
}

const staticProgram = `package main

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync"
	"syscall"
)

// opened says that an open of path gave a new descriptor, above the standard
// ones, of what was asked for: the device itself, or the opener's file.
func opened(path string) bool {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil || fd <= 2 {
		return false // closing 0, 1 or 2 here would change the later numbers
	}
	defer syscall.Close(fd)
	var got, want syscall.Stat_t
	if len(path) > 5 && path[:5] == "/dev/" {
		return syscall.Fstat(fd, &got) == nil && syscall.Stat(path, &want) == nil && got.Rdev == want.Rdev
	}
	b := make([]byte, 500)
	n, err := syscall.Read(fd, b)
	return err == nil && string(b[:n]) == "opener:"+path
}

func main() {
	fmt.Fprintln(os.Stderr, os.Getppid())
	rounds, _ := strconv.Atoi(os.Args[3])
	var wg sync.WaitGroup
	var mu sync.Mutex
	wrong := 0
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.LockOSThread()
			for range rounds {
				ok := opened(os.Args[1])
				b, err2 := os.ReadFile(os.Args[2])
				if !ok || err2 != nil || string(b) != "plain" {
					mu.Lock()
					wrong++
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	fmt.Println("wrong:", wrong)
}
`

// buildStatic builds staticProgram: its arguments are a matching file, another
// one and how often each of 16 threads reads both; it says the supervisor's pid
// on stderr first.
func buildStatic(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "main.go"), []byte(staticProgram), 0o600)
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module static\n\ngo 1.24\n"), 0o600)
	build := exec.Command("go", "build", "-p", "2", "-o", "static", ".")
	build.Dir, build.Env = dir, append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return filepath.Join(dir, "static")
}

func testStatic(t *testing.T, b *bench) {
	out, _ := b.finish(b.command(buildStatic(t), b.file("video1"), b.file("other"), "100"))
	wantLines(t, out, "wrong: 0")
}

// A signal can interrupt each of the supervisor's ioctls; no call may be left
// without an answer, or get a wrong one, for that.
func testSignalsWhileAnswering(t *testing.T, b *bench) {
	cmd := b.command(buildStatic(t), "/dev/zero", b.file("other"), "1500")
	var out bytes.Buffer
	cmd.Stdout = &out
	errOut, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var sup int
	if _, err := fmt.Fscan(errOut, &sup); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	end := time.After(patience)
	for {
		select {
		case err := <-done:
			if err != nil || out.String() != "wrong: 0\n" {
				t.Errorf("%v, %q", err, out.String())
			}
			return
		case <-end:
			cmd.Process.Kill()
			t.Fatal("a call was left without an answer")
		default:
		}
		tasks, _ := os.ReadDir(fmt.Sprintf("/proc/%d/task", sup))
		for _, task := range tasks {
			if tid, err := strconv.Atoi(task.Name()); err == nil {
				unix.Tgkill(sup, tid, unix.SIGUSR1)
			}
		}
		time.Sleep(100 * time.Microsecond) // the pace of the signals, not a wait
	}
}

// The SIGCONT that ends a stop can come before with-devices has stopped itself,
// so the supervisor goes on until it hears from it. The test is the
// with-devices here, one that did not feel the first SIGCONT.
func testContinuedTooEarly(t *testing.T, b *bench) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	ours, theirs := os.NewFile(uintptr(pair[0]), "ours"), os.NewFile(uintptr(pair[1]), "theirs")
	defer ours.Close()
	cont := make(chan os.Signal, 100)
	signal.Notify(cont, unix.SIGCONT)
	defer signal.Stop(cont)

	sup := exec.Command(b.bin, "claustrum-supervisor")
	sup.Env = append(os.Environ(), b.f.env())
	sup.ExtraFiles = []*os.File{theirs}
	stdout, err := sup.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sup.Start(); err != nil {
		t.Fatal(err)
	}
	theirs.Close()
	defer sup.Process.Kill()
	out := gob.NewEncoder(ours)
	out.Encode(supervisorConfig{Cmd: []string{"sh", "-c", "echo $$; exec sleep 100"}, Fd3: -1})
	var prog int
	if _, err := fmt.Fscan(stdout, &prog); err != nil {
		t.Fatal(err)
	}
	reports := make(chan report, 10)
	go func() {
		in := gob.NewDecoder(ours)
		for {
			var r report
			if in.Decode(&r) != nil {
				return
			}
			reports <- r
		}
	}()
	expect := func(what byte) {
		t.Helper()
		select {
		case r := <-reports:
			if r.What != what {
				t.Fatalf("report %c, want %c", r.What, what)
			}
		case <-time.After(patience):
			t.Fatalf("no report %c", what)
		}
	}
	continued := func(which string) {
		t.Helper()
		select {
		case <-cont:
		case <-time.After(patience):
			t.Fatalf("no %s SIGCONT", which)
		}
	}
	unix.Kill(prog, unix.SIGSTOP)
	expect(reportStopped)
	unix.Kill(prog, unix.SIGKILL)
	expect(reportKilled)
	continued("first")
	continued("second")
	out.Encode(-1) // continued, after the stop of that number
	waitFor(t, sup)
}

// A listener that fails is closed: its callers then get ENOSYS, and none waits
// for an answer that will not come.
func TestServeClosesAFailedListener(t *testing.T) {
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer unix.Close(p[1])
	unused := (&supervisor{}).serve(p[0]) // a pipe: receiving from it fails
	select {
	case <-unused:
	case <-time.After(patience):
		t.Fatal("the listener is still served")
	}
	signal.Ignore(unix.SIGPIPE)
	defer signal.Reset(unix.SIGPIPE)
	if _, err := unix.Write(p[1], []byte("x")); err != unix.EPIPE {
		t.Errorf("the listener is still open: write says %v", err)
	}
}

func testSideBySide(t *testing.T, b *bench) {
	release := b.f.hold(b.file("video-slow"))
	defer release()
	b.file("video0")
	r := b.start(`
t = threading.Thread(target=lambda: say(show(D + "/video-slow")))
t.start()
sys.stdin.readline()
say(show(D + "/video0"))
t.join()
`)
	b.f.arrival()
	r.say("")
	r.expect("opener:$D/video0")
	release()
	r.expect("opener:$D/video-slow")
	r.wait()
}

// A signal that is handled does not break off a call that waits for the opener;
// one that kills does not wait for it.
func testSignalInOpen(t *testing.T, b *bench) {
	slow := b.file("video-slow")
	release := b.f.hold(slow)
	defer release()
	r := b.start(`
got = []
signal.signal(signal.SIGUSR1, lambda *a: got.append(1))
say(os.getpid())
say(show(D + "/video-slow"), len(got))
show(D + "/video-slow")
`)
	pid := r.pid()
	b.f.arrival()
	unix.Kill(pid, unix.SIGUSR1)
	release()
	r.expect("opener:$D/video-slow 1")
	b.f.arrival()
	if st := r.wait(); st.ExitStatus() != 0 {
		t.Errorf("exit %d: %s", st.ExitStatus(), r.err)
	}

	release = b.f.hold(slow)
	defer release()
	r = b.start(`
say(os.getpid())
show(D + "/video-slow")
`)
	pid = r.pid()
	fd := watch(t, pid)
	b.f.arrival()
	unix.Kill(pid, unix.SIGINT) // python turns SIGINT into an exception
	unix.Kill(pid, unix.SIGKILL)
	gone(t, fd, "the killed caller")
	if st := r.wait(); !st.Signaled() || st.Signal() != unix.SIGKILL {
		t.Errorf("ended %#x", st)
	}
}

func testOpenerGone(t *testing.T, b *bench) {
	b.file("video0")
	r := b.start(`
for line in sys.stdin:
    say(show(D + "/video0"))
`)
	r.say("")
	r.expect("opener:$D/video0")
	b.f.stop()
	r.say("")
	r.expect("plain") // as without
	r.say("")
	r.expect("plain")
	r.in.Close()
	r.wait()
}

// The opener may close a connection that lies idle: the next call asks anew.
func testReconnect(t *testing.T, b *bench) {
	b.file("video0")
	r := b.start(`
for line in sys.stdin:
    say(show(D + "/video0"))
`)
	for range 3 {
		r.say("")
		r.expect("opener:$D/video0")
		b.f.drop()
	}
	r.in.Close()
	r.wait()
}

// with-devices stops when the program does, and goes on when the program does;
// continued itself, it continues the program.
func testStopByAnother(t *testing.T, b *bench) {
	r := b.start(`
say(os.getpid())
for line in sys.stdin:
    say("got", line.strip())
`)
	prog, self := r.pid(), r.cmd.Process.Pid
	changed := func(what string, is func(syscall.WaitStatus) bool) {
		t.Helper()
		done := make(chan syscall.WaitStatus, 1)
		go func() {
			var st syscall.WaitStatus
			syscall.Wait4(self, &st, syscall.WUNTRACED|syscall.WCONTINUED, nil)
			done <- st
		}()
		select {
		case st := <-done:
			if !is(st) {
				t.Fatalf("with-devices not %s: %#x", what, st)
			}
		case <-time.After(patience):
			unix.Kill(prog, unix.SIGKILL)
			t.Fatalf("with-devices not %s", what)
		}
	}
	for _, resumed := range []int{prog, self} {
		unix.Kill(prog, unix.SIGSTOP)
		changed("stopped", syscall.WaitStatus.Stopped)
		unix.Kill(resumed, unix.SIGCONT)
		changed("continued", syscall.WaitStatus.Continued)
		r.say("on")
		r.expect("got on")
	}
	r.in.Close()
	r.wait()
}

// with-devices says that it was continued after a stop; by the time the
// supervisor reads that, the program may have been stopped anew, which must
// stand. The supervisor is held still to bring that order about.
func testLateContinue(t *testing.T, b *bench) {
	r := b.start(`
say(os.getpid())
say(os.getppid())
for line in sys.stdin:
    say("got", line.strip())
`)
	prog, sup, self := r.pid(), r.pid(), r.cmd.Process.Pid
	supFd := watch(t, sup)
	conn, err := unix.PidfdGetfd(supFd, 3, 0) // its end of the pair with self
	if err != nil {
		t.Skipf("pidfd_getfd: %v", err)
	}
	defer unix.Close(conn)
	stops := func() {
		t.Helper()
		done := make(chan struct{})
		go func() {
			var st syscall.WaitStatus
			for !st.Stopped() {
				if _, err := syscall.Wait4(self, &st, syscall.WUNTRACED, nil); err != nil {
					return
				}
			}
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(patience):
			unix.Kill(prog, unix.SIGKILL)
			t.Fatal("with-devices did not stop")
		}
	}
	for range 10 {
		unix.Kill(prog, unix.SIGSTOP)
		stops()
		unix.Kill(sup, unix.SIGSTOP)
		inState(t, sup, 'T')
		unix.Kill(prog, unix.SIGCONT)
		unix.Kill(prog, unix.SIGSTOP)
		inState(t, prog, 'T')
		unix.Kill(self, unix.SIGCONT)
		p := []unix.PollFd{{Fd: int32(conn), Events: unix.POLLIN}}
		n, err := 0, error(unix.EINTR)
		for err == unix.EINTR {
			n, err = unix.Poll(p, int(patience/time.Millisecond))
		}
		if n != 1 {
			t.Fatalf("nothing from with-devices: %v", err)
		}
		unix.Kill(sup, unix.SIGCONT)
		stops() // the newer stop is reported
		inState(t, prog, 'T')
		unix.Kill(self, unix.SIGCONT)
		r.say("on")
		r.expect("got on")
	}
	r.in.Close()
	r.wait()
}

// inState waits for the state of a process that is not ours: there is no event
// for it, so it is read until it shows.
func inState(t *testing.T, pid int, want byte) {
	t.Helper()
	for end := time.Now().Add(patience); ; runtime.Gosched() {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if i := bytes.LastIndexByte(stat, ')'); err == nil && i+2 < len(stat) && stat[i+2] == want {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%d is not in state %c: %s", pid, want, stat)
		}
	}
}

// A program that ends while it is stopped ends with-devices too, though nobody
// continues that.
func testKilledStopped(t *testing.T, b *bench) {
	r := b.start(sleeper)
	prog, self := r.pid(), r.cmd.Process.Pid
	unix.Kill(prog, unix.SIGSTOP)
	var st syscall.WaitStatus
	for !st.Stopped() {
		if _, err := syscall.Wait4(self, &st, syscall.WUNTRACED, nil); err != nil {
			t.Fatal(err)
		}
	}
	unix.Kill(prog, unix.SIGKILL)
	if st := r.wait(); !st.Signaled() || st.Signal() != unix.SIGKILL {
		t.Errorf("ended %v", r.cmd.ProcessState)
	}
}

// The supervisor lasts as long as a process with the filter does, not longer.
func testSupervisorEnds(t *testing.T, b *bench) {
	for _, script := range []string{
		`
say(os.getppid())
sys.stdin.readline()
`,
		`
r, w = os.pipe()
if os.fork() == 0:
    say(os.getppid())
    sys.stdin.readline()
    os._exit(0)
`,
	} {
		in, hold, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd := b.command(python(t), "-c", prelude+script)
		cmd.Stdin = in
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		in.Close()
		var sup int
		if _, err := fmt.Fscan(out, &sup); err != nil {
			t.Fatal(err)
		}
		fd := watch(t, sup)
		hold.Close()
		gone(t, fd, "the supervisor")
		waitFor(t, cmd)
	}
}

func TestSameWorld(t *testing.T) {
	own, err := worldOf("self")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		own  worldID
		tid  int
		want bool
	}{
		{"this process", own, os.Getpid(), true},
		{"other mounts", worldID{"mnt:[1]", own.dev, own.ino}, os.Getpid(), false},
		{"another root", worldID{own.mounts, own.dev, own.ino + 1}, os.Getpid(), false},
		{"a root on another filesystem", worldID{own.mounts, own.dev + 1, own.ino}, os.Getpid(), false},
		{"no such thread", own, 1 << 30, false},
	} {
		if got := (&supervisor{own: c.own}).sameWorld(c.tid); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

const noSessionNote = "claustrum: no device patterns in this session; running CMD without them\n"

func testNobody(t *testing.T, b *bench) {
	video := b.file("video0")
	wrong := b.f.key
	wrong[0] ^= 1
	for _, c := range []struct{ name, value string }{
		{"not set", ""},
		{"no socket", "@clwd-nobody#" + strings.Repeat("0", 32)},
		{"not an address", "nonsense"},
		{"wrong secret", b.f.sock + "#" + hex.EncodeToString(wrong[:])},
	} {
		cmd := b.command("sh", "-c", `cat "$1"; echo; exit 5`, "sh", video)
		cmd.Env = slices.DeleteFunc(cmd.Env, func(s string) bool { return strings.HasPrefix(s, envDevices+"=") })
		if c.value != "" {
			cmd.Env = append(cmd.Env, envDevices+"="+c.value)
		}
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err := startAndWait(t, cmd)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 5 || out.String() != "plain\n" || errOut.String() != noSessionNote {
			t.Errorf("%s: %v, stdout %q, stderr %q", c.name, err, out.String(), errOut.String())
		}
	}
}

func testInside(t *testing.T, b *bench) {
	video := b.file("video0")
	out, errOut := b.finish(b.command(b.bin, "with-devices", "--", "cat", video))
	if out != "opener:"+video {
		t.Errorf("stdout %q", out)
	}
	// The outer one still answers: the line does not say that devices are missing.
	if !strings.HasPrefix(errOut, "claustrum: with-devices adds nothing here: ") || !strings.HasSuffix(errOut, "; running CMD as it is\n") || strings.Count(errOut, "\n") != 1 {
		t.Errorf("stderr %q", errOut)
	}
}

func testWithDenyTCP(t *testing.T, b *bench) {
	requireLandlock(t)
	video := b.file("video0")
	cmd := exec.Command(b.bin, "--no-fs", "--deny-tcp", "6379", "--",
		"/usr/bin/env", b.f.env(), b.bin, "with-devices", "--", "cat", video)
	out, errOut := b.finish(cmd)
	if out != "opener:"+video || errOut != "" {
		t.Errorf("stdout %q, stderr %q", out, errOut)
	}
}

func testUsage(t *testing.T, b *bench) {
	for _, args := range [][]string{{}, {"--"}, {"true"}} {
		cmd := exec.Command(b.bin, append([]string{"with-devices"}, args...)...)
		out, _ := cmd.CombinedOutput()
		if cmd.ProcessState.ExitCode() != exitUsage || !strings.Contains(string(out), "with-devices -- CMD") {
			t.Errorf("%q: exit %d, %q", args, cmd.ProcessState.ExitCode(), out)
		}
	}
}

// The program's own exit code, and its own signal.
func testEnds(t *testing.T, b *bench) {
	for _, code := range []int{0, 1, 7, 255} {
		cmd := b.command("sh", "-c", fmt.Sprintf("exit %d", code))
		cmd.Run()
		if got := cmd.ProcessState.ExitCode(); got != code {
			t.Errorf("exit %d, want %d", got, code)
		}
	}
	for _, sig := range []syscall.Signal{unix.SIGHUP, unix.SIGINT, unix.SIGQUIT, unix.SIGABRT, unix.SIGKILL,
		unix.SIGUSR1, unix.SIGUSR2, unix.SIGSEGV, unix.SIGPIPE, unix.SIGALRM, unix.SIGTERM} {
		cmd := b.command(python(t), "-c", fmt.Sprintf(
			"import os,signal,resource; resource.setrlimit(resource.RLIMIT_CORE,(0,0))\nif %d != 9: signal.signal(%d, signal.SIG_DFL)\nos.kill(os.getpid(), %d)", sig, sig, sig))
		startAndWait(t, cmd)
		st := cmd.ProcessState.Sys().(syscall.WaitStatus)
		if !st.Signaled() || st.Signal() != sig {
			t.Errorf("%v: ended with %v", sig, cmd.ProcessState)
		}
	}
}

func testNotFound(t *testing.T, b *bench) {
	cmd := b.command("no-such-program-here")
	out, _ := cmd.CombinedOutput()
	if cmd.ProcessState.ExitCode() != exitNotFound || !strings.Contains(string(out), "no-such-program-here") {
		t.Errorf("exit %d, %q", cmd.ProcessState.ExitCode(), out)
	}
}

// The program has the caller's descriptors, descriptor 3 too, and the
// supervisor keeps none of them.
func testDescriptors(t *testing.T, b *bench) {
	for _, extra := range []int{0, 1, 3} {
		cmd := b.command(python(t), "-c", `
import os, sys
for fd in range(3, 12):
    try:
        os.write(fd, b"fd%d;" % fd)
    except OSError:
        pass
print("done")
`)
		var pipes []*os.File
		for range extra {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			pipes = append(pipes, r)
			cmd.ExtraFiles = append(cmd.ExtraFiles, w)
		}
		out, errOut := b.finish(cmd)
		if out != "done\n" || errOut != "" {
			t.Errorf("stdout %q, stderr %q", out, errOut)
		}
		for i, r := range pipes {
			cmd.ExtraFiles[i].Close()
			got, _ := io.ReadAll(r)
			if want := fmt.Sprintf("fd%d;", 3+i); string(got) != want {
				t.Errorf("descriptor %d: %q, want %q", 3+i, got, want)
			}
		}
	}

	r, w, _ := os.Pipe()
	defer r.Close()
	p := b.start(`
say(os.getppid())
sys.stdin.readline()
`)
	sup := p.pid()
	p.in.Close()
	p.wait()
	_ = sup
	w.Close()

	cmd := b.command(python(t), "-c", `
import os, sys
print(os.getppid(), flush=True)
sys.stdin.readline()
`)
	cmd.ExtraFiles = []*os.File{os.Stderr}
	p = startRunning(t, cmd)
	sup = p.pid()
	fds, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", sup))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fds {
		to, _ := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", sup, f.Name()))
		ok := strings.HasPrefix(to, "socket:") || strings.HasPrefix(to, "anon_inode:") || to == "/dev/null"
		if !ok {
			t.Errorf("the supervisor holds %s: %s", f.Name(), to)
		}
	}
	p.in.Close()
	p.wait()
}

// What a program inherits is what it would get without with-devices. (A closed
// standard descriptor is /dev/null after any claustrum start: the Go runtime's.)
func testSame(t *testing.T, b *bench) {
	const script = `
import os, resource, signal
print("fds", sorted(os.listdir("/proc/self/fd")))
for line in open("/proc/self/status"):
    if line.startswith(("SigBlk", "SigIgn", "NoNewPrivs:no")):
        print(line.strip())
print("nofile", resource.getrlimit(resource.RLIMIT_NOFILE))
m = os.umask(0); print("umask", m)
print("group", os.getpgrp(), "session", os.getsid(0))
`
	py := python(t)
	for _, before := range []string{
		``,
		`trap '' INT HUP;`,
		`trap '' TSTP TTIN TTOU;`,
		`exec 3</dev/null 7</dev/null; umask 027; ulimit -n 200;`,
	} {
		run := func(prefix ...string) string {
			args := append([]string{"-c", before + ` exec "$@"`, "sh"}, prefix...)
			cmd := exec.Command("sh", append(args, py, "-c", script)...)
			cmd.Env = b.command().Env
			out, errOut := b.finish(cmd)
			return out + errOut
		}
		plain, with := run(), run(b.bin, "with-devices", "--")
		if plain != with {
			t.Errorf("%q:\nwithout: %s\nwith: %s", before, plain, with)
		}
	}
}

// A child that stays when the program ended goes on opening devices, and does
// not keep the caller waiting for the end of the output.
func testLeftBehind(t *testing.T, b *bench) {
	b.file("video0")
	for _, name := range []string{"go", "result"} {
		if err := unix.Mkfifo(filepath.Join(b.work, name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out, errOut := b.py(`
if os.fork() == 0:
    null = os.open("/dev/null", os.O_RDWR)
    for fd in (0, 1, 2):
        os.dup2(null, fd)
    open(W + "/go").read()
    with open(W + "/result", "w") as f:
        f.write("%d %s" % (os.getppid(), show(D + "/video0")))
    os._exit(0)
say("main done")
`)
	if out != "main done\n" || errOut != "" {
		t.Errorf("stdout %q, stderr %q", out, errOut)
	}
	// Opening a fifo waits for the other end: bounded, so that a child that
	// never got so far fails the test.
	var got []byte
	done := make(chan error, 1)
	go func() {
		err := os.WriteFile(filepath.Join(b.work, "go"), []byte("go"), 0o600)
		if err == nil {
			got, err = os.ReadFile(filepath.Join(b.work, "result"))
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(patience):
		t.Fatal("the child did not answer")
	}
	var sup int
	var what string
	fmt.Sscan(string(got), &sup, &what)
	if what != "opener:$D/video0" {
		t.Errorf("the child got %q", got)
	}
}

// TERM, HUP, USR1 and USR2 reach the program, sent to with-devices or to the
// whole process group; INT and QUIT sent to with-devices alone do nothing.
func testSignals(t *testing.T, b *bench) {
	b.file("video0")
	cmd := b.command(python(t), "-c", prelude+`
r, w = os.pipe()
os.set_blocking(w, False)
signal.set_wakeup_fd(w)
for s in (signal.SIGTERM, signal.SIGHUP, signal.SIGUSR1, signal.SIGUSR2, signal.SIGINT, signal.SIGQUIT):
    signal.signal(s, lambda *a: None)
say("ready")
while True:
    for s in os.read(r, 1):
        say(signal.Signals(s).name, show(D + "/video0"))
`)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	r := startRunning(t, cmd)
	r.expect("ready")
	p := cmd.Process.Pid
	unix.Kill(p, unix.SIGINT)
	unix.Kill(p, unix.SIGQUIT)
	for _, s := range []syscall.Signal{unix.SIGTERM, unix.SIGHUP, unix.SIGUSR1, unix.SIGUSR2} {
		unix.Kill(p, s)
		r.expect(unix.SignalName(s) + " opener:$D/video0")
	}
	// To the group, the program gets them itself, and TERM and USR1 once more
	// from with-devices; two that are pending at once arrive as one.
	seen := map[string]bool{}
	for _, s := range []syscall.Signal{unix.SIGINT, unix.SIGTERM, unix.SIGUSR1} {
		unix.Kill(-p, s)
		want := unix.SignalName(s) + " opener:$D/video0"
		got := r.line()
		for got != want && seen[got] {
			got = r.line()
		}
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
		seen[want] = true
	}
	unix.Kill(-p, unix.SIGKILL)
	r.wait()
}

const sleeper = `
say(os.getpid())
say(os.getppid())
while True:
    signal.pause()
`

func testKillSupervisor(t *testing.T, b *bench) {
	r := b.start(sleeper)
	prog := watch(t, r.pid())
	unix.Kill(r.pid(), unix.SIGKILL)
	gone(t, prog, "the program")
	if st := r.wait(); !st.Signaled() || st.Signal() != unix.SIGKILL {
		t.Errorf("ended %v", r.cmd.ProcessState)
	}
}

func testKillParent(t *testing.T, b *bench) {
	for _, stopped := range []bool{false, true} {
		r := b.start(sleeper)
		pid := r.pid()
		prog := watch(t, pid)
		sup := watch(t, r.pid())
		if stopped {
			unix.Kill(pid, unix.SIGSTOP)
		}
		r.cmd.Process.Kill()
		gone(t, prog, "the program")
		gone(t, sup, "the supervisor")
		r.wait()
	}
}

// terminal is a pseudo-terminal with a session on it.
type terminal struct {
	t      *testing.T
	master *os.File
	cmd    *exec.Cmd

	mu   sync.Mutex
	more *sync.Cond
	seen []byte
	at   int
	eof  bool
}

func newTerminal(t *testing.T, cmd *exec.Cmd) *terminal {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Skipf("no pseudo-terminals: %v", err)
	}
	master := os.NewFile(uintptr(fd), "ptmx")
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	term := &terminal{t: t, master: master, cmd: cmd}
	term.more = sync.NewCond(&term.mu)
	t.Cleanup(func() { cmd.Process.Kill(); master.Close() })
	go func() {
		b := make([]byte, 4096)
		for {
			n, err := master.Read(b)
			term.mu.Lock()
			term.seen = append(term.seen, b[:n]...)
			term.eof = err != nil
			term.more.Broadcast()
			term.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return term
}

// expect waits until s shows on the terminal, after what was matched before.
func (p *terminal) expect(s string) {
	p.t.Helper()
	late := false
	timer := time.AfterFunc(patience, func() {
		p.mu.Lock()
		late = true
		p.more.Broadcast()
		p.mu.Unlock()
	})
	defer timer.Stop()
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if i := bytes.Index(p.seen[p.at:], []byte(s)); i >= 0 {
			p.at += i + len(s)
			return
		}
		if late || p.eof {
			p.t.Fatalf("no %q on the terminal; it shows %q", s, p.seen)
		}
		p.more.Wait()
	}
}

func (p *terminal) send(s string) {
	p.t.Helper()
	if _, err := p.master.WriteString(s); err != nil {
		p.t.Fatal(err)
	}
}

func testCtrlC(t *testing.T, b *bench) {
	// The program handles it: its own exit code.
	term := newTerminal(t, b.command(python(t), "-c", `
import os, signal, sys
r, w = os.pipe()
os.set_blocking(w, False)
signal.set_wakeup_fd(w)  # waiting on it, a signal that comes early is not lost
signal.signal(signal.SIGINT, lambda *a: sys.exit(5))
print("rea" + "dy", flush=True)
os.read(r, 1)
`))
	term.expect("ready")
	term.send("\x03")
	waitFor(t, term.cmd)
	if code := term.cmd.ProcessState.ExitCode(); code != 5 {
		t.Errorf("handled: %v", term.cmd.ProcessState)
	}
	// It does not: the same signal ends with-devices.
	for key, sig := range map[string]syscall.Signal{"\x03": unix.SIGINT, "\x1c": unix.SIGQUIT} {
		term = newTerminal(t, b.command("sh", "-c", "ulimit -c 0; echo rea''dy; exec sleep 100"))
		term.expect("ready")
		term.send(key)
		waitFor(t, term.cmd)
		st := term.cmd.ProcessState.Sys().(syscall.WaitStatus)
		if !st.Signaled() || st.Signal() != sig {
			t.Errorf("%v: %v", sig, term.cmd.ProcessState)
		}
	}
}

func testTerminalClosed(t *testing.T, b *bench) {
	term := newTerminal(t, b.command(python(t), "-c", `
import os, signal
print("pid", os.getpid(), os.getppid(), ".", flush=True)
signal.pause()
`))
	term.expect("pid ")
	term.expect(" .")
	term.mu.Lock()
	var pid, sup int
	fmt.Sscanf(string(term.seen), "pid %d %d", &pid, &sup)
	term.mu.Unlock()
	prog, s := watch(t, pid), watch(t, sup)
	term.master.Close()
	gone(t, prog, "the program")
	gone(t, s, "the supervisor")
	waitFor(t, term.cmd)
	st := term.cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !st.Signaled() || st.Signal() != unix.SIGHUP {
		t.Errorf("%v", term.cmd.ProcessState)
	}
}

// A shell with job control: Ctrl-Z, fg, and a program that ignores Ctrl-Z.
func testCtrlZ(t *testing.T, b *bench) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	b.file("video0")
	script := filepath.Join(b.work, "p.py")
	os.WriteFile(script, []byte(prelude+`
if len(sys.argv) > 1:
    signal.signal(signal.SIGTSTP, signal.SIG_IGN)
    signal.signal(signal.SIGINT, signal.SIG_DFL)
say("rea" + "dy")
for line in sys.stdin:
    say("got", line.strip(), show(D + "/video0"))
`), 0o600)
	sh := exec.Command(bash, "--norc", "--noprofile", "--noediting", "-i")
	sh.Env = append(b.command().Env, "PS1=$ ", "PY="+python(t), "BIN="+b.bin)
	sh.Dir = b.work
	term := newTerminal(t, sh)
	got := func(s string) string { return "got " + s + " opener:$D/video0" }

	term.send("\"$BIN\" with-devices -- \"$PY\" p.py\n")
	term.expect("ready")
	term.send("one\n")
	term.expect(got("one"))
	for _, round := range []string{"two", "three"} {
		term.send("\x1a")
		term.expect("Stopped")
		term.send("echo back-$((1+1))\n")
		term.expect("back-2")
		term.send("fg\n")
		term.expect("p.py")
		term.send(round + "\n")
		term.expect(got(round))
	}
	term.send("\x04")
	term.send("echo status-$?\n")
	term.expect("status-0")

	// In the background, reading the terminal stops it; fg goes on.
	term.send("set -b\n") // say at once when a job stops
	term.send("\"$BIN\" with-devices -- \"$PY\" p.py &\n")
	term.expect("ready")
	term.send("\n")
	term.expect("Stopped")
	term.send("fg\n")
	term.expect("p.py")
	term.send("bg\n")
	term.expect(got("bg"))
	term.send("\x04")
	term.send("echo status-$?\n")
	term.expect("status-0")

	term.send("\"$BIN\" with-devices -- \"$PY\" p.py ignore\n")
	term.expect("ready")
	term.send("\x1a")
	term.send("four\n")
	term.expect(got("four"))
	term.send("\x03")
	term.expect("$ ") // typed earlier, the program might read it
	term.send("echo status-$?\n")
	term.expect("status-130")
}

func testProbe(t *testing.T, b *bench) {
	cmd := exec.Command(b.bin, "probe-devices")
	out, errOut := b.finish(cmd)
	if out != "devices: on\n" || errOut != "" {
		t.Errorf("stdout %q, stderr %q", out, errOut)
	}
	// Under another filter that watches calls there cannot be a second one.
	out, _ = b.finish(b.command(b.bin, "probe-devices"))
	if !strings.HasPrefix(out, "devices: unavailable: ") {
		t.Errorf("stdout %q", out)
	}
}

// arrival waits until a held request has come in.
func (f *fakeOpener) arrival() {
	f.t.Helper()
	select {
	case <-f.arrived:
	case <-time.After(patience):
		f.t.Fatal("the opener was not asked")
	}
}
