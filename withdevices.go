package main

// claustrum with-devices: runs a command whose opens of matching devices are
// answered by the opener. Three processes, all in the caller's process group:
//
//   - with-devices is what the caller started. It waits, passes signals on,
//     stops when the program stops, and ends as the program ends.
//   - The supervisor, its child, answers the program's opens. It is the
//     subreaper of everything the program starts, and lives as long as a process
//     with the filter does. It holds none of the caller's descriptors.
//   - The program, the supervisor's child, installs the filter itself and execs
//     the command.
//
// The supervisor is no safety boundary: whatever it does not get from the opener
// it leaves to the kernel ("continue"), which decides as without it.

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// openKind is the shape of a call's arguments.
type openKind int

const (
	kindOpen openKind = iota + 1
	kindCreat
	kindOpenat
	kindOpenat2
)

// openArch and openCalls describe this machine; opens_<arch>.go sets them.
var (
	openArch  uint32
	openCalls map[uint32]openKind
)

const (
	noSession  = "claustrum: no device patterns in this session; running CMD without them"
	noDevices  = "claustrum: devices unavailable: %s; running without them\n"
	noFilter   = "claustrum: with-devices adds nothing here: %s; running CMD as it is\n"
	selfBinary = "/proc/self/exe"
	// whichTimeout bounds the wait for the opener at the start.
	whichTimeout = 5 // seconds
)

// ---- the opener, as the other side of its socket ----

type openerClient struct {
	sock string
	key  secret

	mu   sync.Mutex
	idle []int // connections that have sent a request: those stay open
}

// newOpenerClient reads the value of CLAUSTRUM_DEVICES: <socket>#<secret>.
func newOpenerClient(value string) (*openerClient, error) {
	i := strings.LastIndexByte(value, '#')
	if i <= 0 {
		return nil, errors.New("no address")
	}
	key, err := hex.DecodeString(value[i+1:])
	o := &openerClient{sock: value[:i]}
	if err != nil || len(key) != len(o.key) {
		return nil, errors.New("no secret")
	}
	copy(o.key[:], key)
	return o, nil
}

func (o *openerClient) dial() (int, error) {
	c, err := unix.Socket(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	if err := unix.Connect(c, &unix.SockaddrUnix{Name: o.sock}); err != nil {
		unix.Close(c)
		return -1, err
	}
	return c, nil
}

// exchange sends one request on c and reads its answer: the errno, the text
// after it, and the descriptor that came along, or -1.
func (o *openerClient) exchange(c int, flags uint32, path string, answer []byte) (syscall.Errno, []byte, int, error) {
	if err := unix.Sendmsg(c, encodeRequest(o.key, flags, path), nil, nil, unix.MSG_NOSIGNAL); err != nil {
		return 0, nil, -1, err
	}
	oob := make([]byte, unix.CmsgSpace(4*4))
	var n, oobn int
	var err error = unix.EINTR
	for err == unix.EINTR {
		n, oobn, _, _, err = unix.Recvmsg(c, answer, oob, unix.MSG_CMSG_CLOEXEC)
	}
	if err != nil {
		return 0, nil, -1, err
	}
	fd := -1
	if messages, err := unix.ParseSocketControlMessage(oob[:oobn]); err == nil {
		for _, m := range messages {
			fds, _ := unix.ParseUnixRights(&m)
			for _, f := range fds {
				if fd < 0 {
					fd = f
				} else {
					unix.Close(f)
				}
			}
		}
	}
	if n < 4 {
		if fd >= 0 {
			unix.Close(fd)
		}
		return 0, nil, -1, errors.New("the opener closed the connection")
	}
	return syscall.Errno(binary.LittleEndian.Uint32(answer)), answer[4:n], fd, nil
}

// patterns asks which patterns there are, as lines "ro <pattern>" or
// "rw <pattern>".
func (o *openerClient) patterns() ([]string, error) {
	c, err := o.dial()
	if err != nil {
		return nil, err
	}
	defer unix.Close(c)
	if err := unix.SetsockoptTimeval(c, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: whichTimeout}); err != nil {
		return nil, err
	}
	errno, text, fd, err := o.exchange(c, flagsWhich, "", make([]byte, 1<<18))
	if fd >= 0 {
		unix.Close(fd)
	}
	if err != nil {
		return nil, err
	}
	if errno != 0 {
		return nil, errno
	}
	return strings.Split(strings.TrimSuffix(string(text), "\n"), "\n"), nil
}

// patternsOf splits the opener's lines. The opener has checked the patterns, and
// it decides each open itself: here they only choose what to ask about.
func patternsOf(lines []string) []devPattern {
	var ps []devPattern
	for _, line := range lines {
		mode, pattern, _ := strings.Cut(line, " ")
		if i := strings.LastIndexByte(pattern, '/'); i > 0 {
			ps = append(ps, devPattern{dir: pattern[:i], name: pattern[i+1:], write: mode == "rw"})
		}
	}
	return ps
}

// open asks for path. Each call has a connection to itself, so none waits for
// another one's answer. ok is false when there is no opener to answer.
func (o *openerClient) open(flags uint32, path string) (fd int, errno syscall.Errno, ok bool) {
	for {
		o.mu.Lock()
		c, kept := -1, false
		if n := len(o.idle); n > 0 {
			c, o.idle, kept = o.idle[n-1], o.idle[:n-1], true
		}
		o.mu.Unlock()
		if !kept {
			var err error
			if c, err = o.dial(); err != nil {
				return -1, 0, false
			}
		}
		errno, _, fd, err := o.exchange(c, flags, path, make([]byte, 64))
		if err != nil {
			unix.Close(c)
			if kept {
				continue // the opener has closed it: ask anew
			}
			return -1, 0, false
		}
		o.mu.Lock()
		o.idle = append(o.idle, c)
		o.mu.Unlock()
		return fd, errno, errno != 0 || fd >= 0
	}
}

// ---- what the two Go stages say to each other ----

// supervisorConfig is the first thing with-devices sends. After it, it sends
// numbers: a signal that the program is to get, or, below zero, that it was
// itself continued after the stop of that number.
type supervisorConfig struct {
	Cmd      []string
	Patterns []string
	Fd3      int // where the caller's descriptor 3 is kept, or -1
}

// report is what the supervisor tells with-devices about the program.
type report struct {
	What  byte
	Value int
	Text  string
}

const (
	reportStopped   = 'T' // Value: how many stops there have been
	reportContinued = 'C'
	reportExited    = 'X' // Value: the exit code
	reportKilled    = 'K' // Value: the signal
	reportFailed    = 'F' // Text: why the program was not started
)

// ---- signals and descriptors ----

// sigaction is the kernel's struct, the same on amd64 and arm64.
type sigaction struct {
	handler, flags, restorer uintptr
	mask                     uint64
}

func ignored(sig syscall.Signal) bool {
	var old sigaction
	_, _, e := unix.RawSyscall6(unix.SYS_RT_SIGACTION, uintptr(sig), 0, uintptr(unsafe.Pointer(&old)), 8, 0, 0)
	return e == 0 && old.handler == 1 // SIG_IGN
}

// catch delivers the signals to ch, but for those the caller had ignored: those
// stay ignored, so that the next stage inherits that. A caught signal, unlike an
// ignored one, is back to its default in the next stage.
func catch(ch chan os.Signal, sigs ...syscall.Signal) {
	for _, s := range sigs {
		if !ignored(s) {
			signal.Notify(ch, s)
		}
	}
}

// dieBy ends this process by the signal; the return value is for the case that
// it does not.
func dieBy(sig syscall.Signal) int {
	runtime.LockOSThread()
	unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) // the program's dump is enough
	signal.Reset(sig)
	var dfl sigaction
	unix.RawSyscall6(unix.SYS_RT_SIGACTION, uintptr(sig), uintptr(unsafe.Pointer(&dfl)), 0, 8, 0, 0)
	var set unix.Sigset_t
	set.Val[(sig-1)/64] = 1 << ((sig - 1) % 64)
	unix.PthreadSigmask(unix.SIG_UNBLOCK, &set, nil)
	unix.Tgkill(unix.Getpid(), unix.Gettid(), sig)
	return 128 + int(sig)
}

// socketPair is closed on exec. Its numbers are the lowest free ones, so what a
// fork opens later lies above them and cannot fall on a descriptor of the
// caller's. No high numbers: growing the descriptor table of a process with
// threads takes tens of milliseconds.
func socketPair(kind int) ([2]int, error) {
	return unix.Socketpair(unix.AF_UNIX, kind|unix.SOCK_CLOEXEC, 0)
}

// descriptorFlags returns the FD_ flags of fd, and whether it is open.
func descriptorFlags(fd int) (int, bool) {
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	return flags, err == nil
}

// startStage starts this binary as one of its private commands, with the
// caller's three standard descriptors and conn as descriptor 3. (All three are
// open: the Go runtime puts /dev/null on a closed one.) Inherited descriptors
// above 3 go on by themselves.
func startStage(args []string, conn int, sys *syscall.SysProcAttr) (int, error) {
	return syscall.ForkExec(selfBinary, append([]string{"claustrum"}, args...), &syscall.ProcAttr{
		Env:   os.Environ(),
		Files: []uintptr{0, 1, 2, uintptr(conn)},
		Sys:   sys,
	})
}

// ---- with-devices ----

// withDevices is `claustrum with-devices`; args are all that follows that word,
// the "--" included.
func withDevices(args []string) int {
	if len(args) < 2 || args[0] != "--" {
		fmt.Fprintln(os.Stderr, "claustrum: usage: claustrum with-devices -- CMD [ARGS...]")
		return exitUsage
	}
	cmd := args[1:]
	var lines []string
	o, err := newOpenerClient(os.Getenv(envDevices))
	if err == nil {
		lines, err = o.patterns()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, noSession)
		return runDirectly(cmd)
	}
	return runSupervised(cmd, lines)
}

func runDirectly(cmd []string) int {
	code, err := execCommand(cmd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "claustrum: %v\n", err)
	}
	return code
}

func runSupervised(cmd, patterns []string) int {
	runtime.LockOSThread()
	// Before anything here takes a descriptor number.
	config := supervisorConfig{Cmd: cmd, Patterns: patterns, Fd3: -1}
	if flags, open := descriptorFlags(3); open && flags&unix.FD_CLOEXEC == 0 {
		fd, err := unix.FcntlInt(3, unix.F_DUPFD, 4)
		if err != nil {
			fmt.Fprintf(os.Stderr, noDevices, err)
			return runDirectly(cmd)
		}
		config.Fd3 = fd
	}
	without := func(why any) int {
		if config.Fd3 >= 0 {
			unix.Close(config.Fd3)
		}
		signal.Reset() // caught, TTOU would repeat a background write for ever
		fmt.Fprintf(os.Stderr, noDevices, why)
		return runDirectly(cmd)
	}

	// INT and QUIT reach the program from the terminal itself, and TSTP, TTIN
	// and TTOU stop it there: this process stops only when the program did.
	signals := make(chan os.Signal, 64)
	catch(signals, unix.SIGINT, unix.SIGQUIT, unix.SIGTSTP, unix.SIGTTIN, unix.SIGTTOU,
		unix.SIGTERM, unix.SIGHUP, unix.SIGUSR1, unix.SIGUSR2)

	pair, err := socketPair(unix.SOCK_STREAM)
	if err != nil {
		return without(err)
	}
	pid, err := startStage([]string{"claustrum-supervisor"}, pair[1], nil)
	unix.Close(pair[1])
	if err != nil {
		unix.Close(pair[0])
		return without(err)
	}
	conn := os.NewFile(uintptr(pair[0]), "supervisor")
	out := gob.NewEncoder(conn)
	var sending sync.Mutex
	send := func(v any) {
		sending.Lock()
		defer sending.Unlock()
		out.Encode(v) // the supervisor's end shows on the reading side
	}
	send(config)
	go func() {
		for s := range signals {
			switch s {
			case unix.SIGTERM, unix.SIGHUP, unix.SIGUSR1, unix.SIGUSR2:
				send(int(s.(syscall.Signal)))
			}
		}
	}()
	reports := make(chan report, 64)
	go func() {
		in := gob.NewDecoder(conn)
		for {
			var r report
			if in.Decode(&r) != nil {
				close(reports)
				return
			}
			reports <- r
		}
	}()

	r, ok := <-reports
	for ok {
		switch r.What {
		case reportExited:
			return r.Value
		case reportKilled:
			return dieBy(syscall.Signal(r.Value))
		case reportFailed:
			return without(r.Text)
		case reportStopped:
			stop := r.Value
			select {
			case r, ok = <-reports: // it went on, or ended, in the meantime
				send(-stop)
				continue
			default:
			}
			// Sent to this thread, so it has taken effect when the call returns.
			unix.Tgkill(unix.Getpid(), unix.Gettid(), unix.SIGSTOP)
			send(-stop)
		}
		r, ok = <-reports
	}
	// The supervisor is gone without a word, and the program with it.
	var status syscall.WaitStatus
	for {
		if _, err := syscall.Wait4(pid, &status, 0, nil); err != syscall.EINTR {
			break
		}
	}
	if status.Signaled() {
		return dieBy(status.Signal())
	}
	signal.Reset()
	fmt.Fprintln(os.Stderr, "claustrum: the supervisor of the devices ended unexpectedly")
	return exitExecFail
}

// ---- the supervisor ----

// inheritedDescriptors are the open ones that would go on into a program.
func inheritedDescriptors() (fds []int) {
	var names []int
	if entries, err := os.ReadDir("/proc/self/fd"); err == nil {
		for _, e := range entries {
			if n, err := strconv.Atoi(e.Name()); err == nil {
				names = append(names, n)
			}
		}
	} else {
		for n := range 4096 {
			names = append(names, n)
		}
	}
	for _, n := range names {
		if flags, open := descriptorFlags(n); open && flags&unix.FD_CLOEXEC == 0 {
			fds = append(fds, n)
		}
	}
	return fds
}

// letGo closes everything of the caller's, so that who reads the program's
// output to its end does not wait for the supervisor.
func letGo(inherited []int) {
	null, err := unix.Open("/dev/null", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		null, err = unix.MemfdCreate("null", unix.MFD_CLOEXEC)
	}
	for std := range 3 {
		if err != nil {
			unix.Close(std)
		} else if null != std {
			unix.Dup3(null, std, 0)
		}
	}
	for _, fd := range inherited {
		if fd > 2 {
			unix.Close(fd)
		}
	}
	unix.Chdir("/")
}

// supervisorMain is the process behind the private first argument
// claustrum-supervisor; what it needs comes over descriptor 3.
func supervisorMain() int {
	// The program dies with the thread that started it (PR_SET_PDEATHSIG), so
	// that thread is this one, for as long as the process lives.
	runtime.LockOSThread()
	unix.CloseOnExec(3)
	inherited := inheritedDescriptors()
	conn := os.NewFile(3, "with-devices")
	in, out := gob.NewDecoder(conn), gob.NewEncoder(conn)
	var config supervisorConfig
	if err := in.Decode(&config); err != nil {
		fmt.Fprintln(os.Stderr, "claustrum: claustrum-supervisor is for claustrum's own use")
		return exitUsage
	}
	parent := os.Getppid()
	fail := func(err error) int {
		out.Encode(report{What: reportFailed, Text: err.Error()})
		return exitExecFail
	}

	// The terminal and the caller signal the whole group; none of that is for
	// this process. (Caught, not ignored: see catch.)
	dropped := make(chan os.Signal, 1)
	catch(dropped, unix.SIGINT, unix.SIGQUIT, unix.SIGHUP, unix.SIGTERM, unix.SIGTSTP,
		unix.SIGTTIN, unix.SIGTTOU, unix.SIGUSR1, unix.SIGUSR2)
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return fail(err)
	}
	changed := make(chan os.Signal, 1) // SIGCHLD: see collect
	signal.Notify(changed, unix.SIGCHLD)
	pair, err := socketPair(unix.SOCK_SEQPACKET)
	if err != nil {
		return fail(err)
	}
	var first [4]byte
	binary.LittleEndian.PutUint32(first[:], uint32(int32(config.Fd3)))
	if _, err := unix.Write(pair[0], first[:]); err != nil {
		return fail(err)
	}
	pid, err := startStage(append([]string{"claustrum-program"}, config.Cmd...), pair[1],
		&syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL})
	if err != nil {
		return fail(err)
	}
	unix.Close(pair[1])
	letGo(inherited)

	s := &supervisor{patterns: patternsOf(config.Patterns)}
	s.opener, _ = newOpenerClient(os.Getenv(envDevices))
	s.own, _ = worldOf("self")

	listeners := make(chan int)
	go receiveListener(pair[0], listeners)
	numbers := make(chan int)
	go func() {
		defer close(numbers)
		for {
			var n int
			if in.Decode(&n) != nil {
				return
			}
			numbers <- n
		}
	}()

	var (
		execed, ended, told bool
		stops, answered     int              // the last stop with-devices went on after
		again               <-chan time.Time // the next SIGCONT for it
		unused              <-chan struct{}  // closed when no process has the filter
		waiting             []int            // signals for the program before it is one
	)
	kill := func(sig int) {
		if !ended {
			unix.Kill(pid, syscall.Signal(sig))
		}
	}
	// wake continues with-devices if it stands stopped for the program, which
	// has gone on or ended without it. It may be about to stop only, and then
	// misses the SIGCONT: repeated until it answers that stop.
	wake := func() {
		if !told && answered < stops && os.Getppid() == parent {
			unix.Kill(parent, unix.SIGCONT)
			again = time.After(10 * time.Millisecond)
		}
	}
	// collect takes every change there is among the children, the adopted ones
	// too. It runs in this loop, so that what with-devices sends is weighed
	// against the program as it is now.
	collect := func() {
		for {
			var status syscall.WaitStatus
			child, err := syscall.Wait4(-1, &status, syscall.WNOHANG|syscall.WUNTRACED|syscall.WCONTINUED, nil)
			switch {
			case err == syscall.EINTR:
			case err != nil || child <= 0:
				return
			case child != pid: // a child that was left behind
			case status.Stopped():
				told = true
				stops++
				out.Encode(report{What: reportStopped, Value: stops})
			case status.Continued():
				out.Encode(report{What: reportContinued})
				told = false
				wake()
			case status.Signaled():
				ended = true
				out.Encode(report{What: reportKilled, Value: int(status.Signal())})
				told = false
				wake()
			default:
				ended = true
				out.Encode(report{What: reportExited, Value: status.ExitStatus()})
				told = false
				wake()
			}
		}
	}
	collect() // what happened before SIGCHLD was asked for
	for !ended || !execed || unused != nil || (answered < stops && os.Getppid() == parent) {
		select {
		case l, ok := <-listeners:
			if ok {
				unused = s.serve(l)
				continue
			}
			// The program's end of the pair closes when it execs, or dies.
			listeners, execed = nil, true
			for _, sig := range waiting {
				kill(sig)
			}
		case n, ok := <-numbers:
			switch {
			case !ok: // with-devices is gone
				numbers = nil
				collect()
				kill(int(unix.SIGKILL)) // unless the program has ended
			case n < 0:
				// Only if the program still is as it stopped then: a late
				// answer must not undo a newer stop.
				collect()
				answered = max(answered, -n)
				if told && -n == stops {
					kill(int(unix.SIGCONT))
				}
			case !execed:
				waiting = append(waiting, n)
			default:
				kill(n)
			}
		case <-again:
			again = nil
			wake()
		case <-changed:
			collect()
		case <-unused:
			unused = nil
		}
	}
	return 0
}

// receiveListener passes on the listener the program sends, if it sends one, and
// closes the channel when the program's end of the pair is closed.
func receiveListener(sock int, to chan<- int) {
	defer close(to)
	for {
		b, oob := make([]byte, 1), make([]byte, unix.CmsgSpace(4))
		n, oobn, _, _, err := unix.Recvmsg(sock, b, oob, unix.MSG_CMSG_CLOEXEC)
		if err == unix.EINTR {
			continue
		}
		if err != nil || (n == 0 && oobn == 0) {
			return
		}
		if messages, err := unix.ParseSocketControlMessage(oob[:oobn]); err == nil && len(messages) == 1 {
			if fds, err := unix.ParseUnixRights(&messages[0]); err == nil && len(fds) == 1 {
				to <- fds[0]
			}
		}
	}
}

// ---- the answers ----

// The kernel's structs of the seccomp notifications.
type notification struct {
	id         uint64
	pid, flags uint32
	nr         int32
	arch       uint32
	ip         uint64
	args       [6]uint64
}

type response struct {
	id    uint64
	val   int64
	errno int32
	flags uint32
}

type addDescriptor struct {
	id                             uint64
	flags, source, target, fdFlags uint32
}

// ioctl is the one way to the listener; its argument is p or, without one,
// value. The kernel does not restart these calls after a signal (the Go
// runtime's preemption is one), so they are repeated. It returns what the call
// returned, which only NOTIF_ADDFD has a use for.
func ioctl(fd int, request uint, p unsafe.Pointer, value uintptr) (int, syscall.Errno) {
	for {
		r, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(request), uintptr(p)+value)
		if e != unix.EINTR {
			return int(r), e
		}
	}
}

func ioctlPointer(fd int, request uint, p unsafe.Pointer) syscall.Errno {
	_, e := ioctl(fd, request, p, 0)
	return e
}

type supervisor struct {
	patterns []devPattern
	opener   *openerClient
	own      worldID
}

// sameWorld says that a name means the same file for the caller as for the
// opener, which is in this process's world: not so with another root or other
// mounts.
func (s *supervisor) sameWorld(tid int) bool {
	w, err := worldOf(strconv.Itoa(tid))
	return err == nil && w == s.own
}

// serve answers the listener's calls, each on its own. The channel is closed
// when no process has the filter any more, or the listener failed: then it is
// closed too, and calls get ENOSYS instead of waiting for an answer.
func (s *supervisor) serve(l int) <-chan struct{} {
	unused := make(chan struct{})
	// Ends the watch for the hang-up: while that polls l, l stays open.
	stop, err := unix.Eventfd(0, unix.EFD_CLOEXEC)
	if err != nil {
		unix.Close(l)
		close(unused)
		return unused
	}
	// Wakes the answering thread on the caller's CPU (Linux 6.6); only speed.
	ioctl(l, unix.SECCOMP_IOCTL_NOTIF_SET_FLAGS, nil, unix.SECCOMP_USER_NOTIF_FD_SYNC_WAKE_UP)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		// A hang-up is always reported.
		fds := []unix.PollFd{{Fd: int32(l)}, {Fd: int32(stop), Events: unix.POLLIN}}
		for {
			_, err := unix.Poll(fds, -1)
			if err != unix.EINTR && (err != nil || fds[0].Revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0 || fds[1].Revents != 0) {
				return
			}
		}
	}()
	failed := make(chan struct{})
	go func() {
		for {
			n := new(notification) // the kernel wants it zeroed
			switch ioctlPointer(l, unix.SECCOMP_IOCTL_NOTIF_RECV, unsafe.Pointer(n)) {
			case 0:
				go s.answer(l, n)
			case unix.ENOENT: // the caller is gone again
			default:
				close(failed)
				return
			}
		}
	}()
	go func() {
		defer close(unused)
		defer unix.Close(stop)
		select {
		case <-watched:
		case <-failed:
			unix.Write(stop, binary.NativeEndian.AppendUint64(nil, 1))
			<-watched
			unix.Close(l)
		}
	}()
	return unused
}

// answer gives the caller a descriptor from the opener or the opener's errno, and
// else lets the call go on as it is.
func (s *supervisor) answer(l int, n *notification) {
	// ENOENT: the caller is gone. Any other errno says that the call has its
	// answer already or that the answer is malformed: nothing to do either way.
	send := func(r response) {
		r.id = n.id
		ioctlPointer(l, unix.SECCOMP_IOCTL_NOTIF_SEND, unsafe.Pointer(&r))
	}
	goOn := func() { send(response{flags: unix.SECCOMP_USER_NOTIF_FLAG_CONTINUE}) }
	// valid says that the call still waits: its thread's number is its own.
	// Any errno, ENOENT for a caller that is gone, says it does not.
	valid := func() bool {
		id := n.id
		return ioctlPointer(l, unix.SECCOMP_IOCTL_NOTIF_ID_VALID, unsafe.Pointer(&id)) == 0
	}

	name, flags, ok := nameOfCall(n)
	if !ok || !valid() || s.opener == nil || !allowedBy(s.patterns, name, flags) {
		goOn()
		return
	}
	if !s.sameWorld(int(n.pid)) || !valid() {
		goOn()
		return
	}
	fd, errno, ok := s.opener.open(flags, name)
	switch {
	case !ok || errno == unix.EACCES: // no opener, or not by a pattern
		goOn()
	case errno != 0:
		send(response{errno: -int32(errno)})
	default:
		defer unix.Close(fd)
		// Two steps, not SECCOMP_ADDFD_FLAG_SEND: with that flag the kernel
		// marks the call answered before the caller has taken the descriptor,
		// and a signal that ends the wait then leaves the open returning 0.
		// Without it an interrupted ADDFD changes nothing and is repeated.
		// Between the two the caller waits, and only its death ends that.
		add := addDescriptor{id: n.id, source: uint32(fd), fdFlags: flags & unix.O_CLOEXEC}
		given, e := ioctl(l, unix.SECCOMP_IOCTL_NOTIF_ADDFD, unsafe.Pointer(&add), 0)
		switch e {
		case 0:
			send(response{val: int64(given)}) // the number in the caller, 0 too
		case unix.ENOENT: // the caller is gone
		default: // such as EMFILE, no free descriptor in the caller: what the open says
			send(response{errno: -int32(e)})
		}
	}
}

// nameOfCall copies the call's path out of the caller and resolves it to the
// clean absolute name of the file it means. ok is false when the call is not one
// for the opener.
func nameOfCall(n *notification) (name string, flags uint32, ok bool) {
	tid := int(n.pid)
	dir := int32(unix.AT_FDCWD)
	var at, resolve uint64
	switch openCalls[uint32(n.nr)] {
	case kindOpen:
		at, flags = n.args[0], uint32(n.args[1])
	case kindCreat:
		at, flags = n.args[0], unix.O_CREAT|unix.O_WRONLY|unix.O_TRUNC
	case kindOpenat:
		dir, at, flags = int32(n.args[0]), n.args[1], uint32(n.args[2])
	case kindOpenat2:
		var how unix.OpenHow
		b := unsafe.Slice((*byte)(unsafe.Pointer(&how)), unsafe.Sizeof(how))
		// A longer struct is one of a later kernel: left to the kernel.
		if n.args[3] != uint64(len(b)) || readMemory(tid, n.args[2], b) != len(b) || how.Flags>>32 != 0 {
			return "", 0, false
		}
		dir, at, flags, resolve = int32(n.args[0]), n.args[1], uint32(how.Flags), how.Resolve
	default:
		return "", 0, false
	}
	if flags&(unix.O_PATH|unix.O_DIRECTORY) != 0 || flags == flagsWhich {
		return "", 0, false
	}
	path, ok := readPath(tid, at)
	if !ok {
		return "", 0, false
	}
	name, ok = resolveName(tid, dir, path, flags, resolve)
	return name, flags, ok
}

// readMemory reads from the caller and returns how much it got.
func readMemory(tid int, at uint64, b []byte) int {
	local := []unix.Iovec{{Base: &b[0]}}
	local[0].SetLen(len(b))
	n, err := unix.ProcessVMReadv(tid, local, []unix.RemoteIovec{{Base: uintptr(at), Len: len(b)}}, 0)
	if err != nil {
		return 0
	}
	return n
}

// readPath copies the caller's string, once, page by page.
func readPath(tid int, at uint64) (string, bool) {
	var path []byte
	b := make([]byte, maxDevPath)
	page := uint64(os.Getpagesize())
	for len(path) < maxDevPath {
		n := readMemory(tid, at, b[:min(page-at%page, 256)])
		if n <= 0 {
			return "", false
		}
		if i := bytes.IndexByte(b[:n], 0); i >= 0 {
			path = append(path, b[:i]...)
			return string(path), len(path) > 0 && len(path) < maxDevPath
		}
		path = append(path, b[:n]...)
		at += uint64(n)
	}
	return "", false
}

// resolveName follows path as the caller's call would: from its folder or the
// descriptor it gave, through "..", links and openat2's RESOLVE flags. Links of
// /proc, such as /proc/self/fd/N, are not followed.
func resolveName(tid int, dir int32, path string, flags uint32, resolve uint64) (string, bool) {
	base := unix.AT_FDCWD
	if path[0] != '/' || resolve&(unix.RESOLVE_BENEATH|unix.RESOLVE_IN_ROOT) != 0 {
		link := fmt.Sprintf("/proc/%d/cwd", tid)
		if dir != unix.AT_FDCWD {
			link = fmt.Sprintf("/proc/%d/fd/%d", tid, dir)
		}
		fd, err := unix.Open(link, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return "", false
		}
		defer unix.Close(fd)
		base = fd
	}
	fd, err := unix.Openat2(base, path, &unix.OpenHow{
		Flags:   uint64(unix.O_PATH | unix.O_CLOEXEC | flags&unix.O_NOFOLLOW),
		Resolve: resolve | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return "", false
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return "", false // O_NOFOLLOW on a link: the kernel's ELOOP
	}
	name, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	return name, err == nil && strings.HasPrefix(name, "/")
}

// worldID is what gives a path its meaning: the mounts and the root.
type worldID struct {
	mounts   string
	dev, ino uint64
}

func worldOf(pid string) (worldID, error) {
	mounts, err := os.Readlink("/proc/" + pid + "/ns/mnt")
	if err != nil {
		return worldID{}, err
	}
	var st unix.Stat_t
	if err := unix.Stat("/proc/"+pid+"/root", &st); err != nil {
		return worldID{}, err
	}
	return worldID{mounts, uint64(st.Dev), st.Ino}, nil
}

// ---- the program ----

// openFilter notifies of the calls that open a file, in this machine's own
// convention; all else is allowed.
func openFilter() []unix.SockFilter {
	body := []unix.SockFilter{load(offNr)}
	for _, nr := range slices.Sorted(maps.Keys(openCalls)) {
		body = append(body, jump(unix.BPF_JEQ, nr, 0, 1), ret(unix.SECCOMP_RET_USER_NOTIF))
	}
	body = append(body, allow)
	prog := []unix.SockFilter{load(offArch), jump(unix.BPF_JEQ, openArch, 0, uint8(len(body)))}
	return append(append(prog, body...), allow)
}

// notifyFilter installs prog on the calling thread and returns its listener.
func notifyFilter(prog []unix.SockFilter) (int, error) {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return -1, fmt.Errorf("no_new_privs: %w", err)
	}
	fprog := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	fd, _, e := unix.RawSyscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER,
		unix.SECCOMP_FILTER_FLAG_NEW_LISTENER|unix.SECCOMP_FILTER_FLAG_WAIT_KILLABLE_RECV, uintptr(unsafe.Pointer(&fprog)))
	switch e {
	case 0:
		return int(fd), nil
	case unix.EBUSY:
		return -1, errors.New("another program already watches the calls of this one")
	}
	return -1, fmt.Errorf("seccomp: %w", e)
}

// programMain is the process behind the private first argument claustrum-program;
// args are all that follows that word.
func programMain(args []string) int {
	// The filter is this thread's, and so is the exec that carries it on.
	runtime.LockOSThread()
	var first [4]byte
	if n, err := unix.Read(3, first[:]); err != nil || n != len(first) || len(args) == 0 {
		fmt.Fprintln(os.Stderr, "claustrum: claustrum-program is for claustrum's own use")
		return exitUsage
	}
	unix.CloseOnExec(3)
	fd3 := int(int32(binary.LittleEndian.Uint32(first[:])))

	l, err := -1, fmt.Errorf("no filter for %s", runtime.GOARCH)
	if len(openCalls) > 0 {
		l, err = notifyFilter(openFilter())
	}
	if err != nil {
		// Not "without them": inside another with-devices that one still answers.
		fmt.Fprintf(os.Stderr, noFilter, err)
	} else {
		// From here on an open by this thread waits for the supervisor, which
		// answers once it has the listener.
		if err := unix.Sendmsg(3, []byte{0}, unix.UnixRights(l), nil, unix.MSG_NOSIGNAL); err != nil {
			fmt.Fprintf(os.Stderr, "claustrum: handing the calls to the supervisor: %v\n", err)
			return exitExecFail
		}
		unix.Close(l)
	}
	if fd3 >= 0 {
		unix.Dup3(fd3, 3, 0)
		unix.Close(fd3)
	}
	return runDirectly(args)
}

// ---- is it possible here ----

// devicesPossible tries what device patterns need, and leaves no trace: the
// filter it installs allows everything and goes with its thread.
func devicesPossible() error {
	if len(openCalls) == 0 {
		return fmt.Errorf("no filter for %s", runtime.GOARCH)
	}
	tried := make(chan error)
	go func() {
		runtime.LockOSThread() // and never unlock: the thread ends here
		tried <- tryListener()
	}()
	if err := <-tried; err != nil {
		return err
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, "/", &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_MAGICLINKS})
	if err != nil {
		return fmt.Errorf("openat2: %w", err)
	}
	unix.Close(fd)
	if fd, err = unix.PidfdOpen(os.Getpid(), 0); err != nil {
		return fmt.Errorf("pidfd_open: %w", err)
	}
	unix.Close(fd)
	return nil
}

func tryListener() error {
	l, err := notifyFilter([]unix.SockFilter{allow})
	if err != nil {
		return err
	}
	defer unix.Close(l)
	// Of a call that does not exist: ENOENT from a kernel that knows the flag.
	add := addDescriptor{id: ^uint64(0), flags: unix.SECCOMP_ADDFD_FLAG_SEND, source: uint32(l)}
	if e := ioctlPointer(l, unix.SECCOMP_IOCTL_NOTIF_ADDFD, unsafe.Pointer(&add)); e != unix.ENOENT {
		return fmt.Errorf("giving a descriptor to a caller: %w", e)
	}
	return nil
}

// probeDevices is `claustrum probe-devices`: it says whether device patterns can
// work here, and exits 0 either way.
func probeDevices() int {
	if err := devicesPossible(); err != nil {
		fmt.Printf("devices: unavailable: %v\n", err)
	} else {
		fmt.Println("devices: on")
	}
	return 0
}
