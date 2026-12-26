package main

// The opener: a process outside the sandbox that opens matching devices for the
// programs inside. It believes nothing it is told: it decides on what it opened
// itself. It reads no other process's memory and runs nothing.

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/landlock-lsm/go-landlock/landlock"
	ll "github.com/landlock-lsm/go-landlock/landlock/syscall"
	"golang.org/x/sys/unix"
)

// openDevice opens the device that path claims to name, if a pattern of ps
// allows it, and returns the descriptor or the errno to answer. EACCES means
// "not by a pattern". The name is only a claim: what is opened is decided on the
// descriptor this process got by walking the name itself.
func openDevice(ps []devPattern, path string, flags uint32) (int, syscall.Errno) {
	if !allowedBy(ps, path, flags) {
		return -1, unix.EACCES
	}
	// From this process's own root, through no link of any kind.
	found, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		if err == unix.ELOOP {
			return -1, unix.EACCES
		}
		return -1, errnoOf(err)
	}
	defer unix.Close(found)
	var st unix.Stat_t
	if err := unix.Fstat(found, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFCHR {
		return -1, unix.EACCES
	}
	if flags&(unix.O_CREAT|unix.O_EXCL) == unix.O_CREAT|unix.O_EXCL {
		return -1, unix.EEXIST
	}
	// Open the very file that was looked at. Never with O_CREAT; without waiting
	// for a serial line, and never taking a terminal as this process's own.
	keep := int(flags) & (unix.O_ACCMODE | unix.O_APPEND | unix.O_DIRECT | unix.O_SYNC | unix.O_NONBLOCK)
	fd, err := unix.Open("/proc/self/fd/"+strconv.Itoa(found), keep|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, errnoOf(err)
	}
	if keep&unix.O_NONBLOCK == 0 {
		fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
		if err == nil {
			_, err = unix.FcntlInt(uintptr(fd), unix.F_SETFL, fl&^unix.O_NONBLOCK)
		}
		if err != nil {
			unix.Close(fd)
			return -1, unix.EACCES
		}
	}
	return fd, 0
}

// errnoOf is the errno of err; what has none is a refusal.
func errnoOf(err error) syscall.Errno {
	var errno syscall.Errno
	if errors.As(err, &errno) && errno != 0 {
		return errno
	}
	return unix.EACCES
}

// maxWorkers is how many requests are worked on at once; connections are not
// limited.
const (
	// openerCommand is the private first argument. openerName is what ps shows
	// for the arguments, openerComm for the command (at most 15 bytes).
	openerCommand = "claustrum-opener"
	openerName    = "claustrum: devices"
	openerComm    = "claustrum-dev"
)

const maxWorkers = 32

// openerExe is what is started as the opener: claustrum itself.
var openerExe = "/proc/self/exe"

// secretWait is how long a connection has to show the secret; until it has, it
// is no client and is closed. A client may then rest as long as it likes.
const secretWait = 2 * time.Second

// sendWait is how long an answer waits for an asker that does not read.
const sendWait = 5 * time.Second

// opener answers the requests of one launch.
type opener struct {
	ps      []devPattern
	secret  secret
	open    func([]devPattern, string, uint32) (int, syscall.Errno) // openDevice
	workers chan struct{}
}

func newOpener(ps []devPattern, s secret) *opener {
	return &opener{ps: ps, secret: s, open: openDevice, workers: make(chan struct{}, maxWorkers)}
}

// serve takes connections until the listener is closed.
func (o *opener) serve(l *net.UnixListener) {
	for {
		c, err := l.AcceptUnix()
		switch {
		case err == nil:
			go o.serveConn(c)
		case errors.Is(err, net.ErrClosed):
			return
		default: // out of descriptors or memory, for now
			time.Sleep(50 * time.Millisecond)
		}
	}
}

func (o *opener) serveConn(c *net.UnixConn) {
	defer c.Close()
	b := make([]byte, maxRequest+1) // one more, so that a longer one shows
	if err := c.SetReadDeadline(time.Now().Add(secretWait)); err != nil {
		return
	}
	for {
		// No room for control messages: descriptors sent here are dropped.
		n, _, _, _, err := c.ReadMsgUnix(b, nil)
		if err != nil || n == 0 || !o.handle(c, b[:n]) {
			return
		}
		// handle goes on only for a request with the secret.
		if err := c.SetReadDeadline(time.Time{}); err != nil {
			return
		}
	}
}

// handle answers one request and reports whether the connection goes on.
func (o *opener) handle(c *net.UnixConn, request []byte) bool {
	s, flags, path, err := decodeRequest(request)
	if len(request) < requestHeader || subtle.ConstantTimeCompare(s[:], o.secret[:]) != 1 {
		send(c, unix.EACCES, "", -1)
		return false
	}
	if err != nil {
		return send(c, unix.EACCES, "", -1)
	}
	if flags == flagsWhich {
		var list strings.Builder
		for _, p := range o.ps {
			mode := "ro"
			if p.write {
				mode = "rw"
			}
			fmt.Fprintf(&list, "%s %s/%s\n", mode, p.dir, p.name)
		}
		return send(c, 0, list.String(), -1)
	}
	fd, errno := func() (int, syscall.Errno) {
		o.workers <- struct{}{}
		defer func() { <-o.workers }()
		// The wait may have been long, and an open acts on a device.
		if askerGone(c) {
			return -1, unix.EACCES
		}
		return o.open(o.ps, path, flags)
	}()
	return send(c, errno, "", fd)
}

// askerGone reports whether the other end of c is closed, or cannot be asked.
func askerGone(c *net.UnixConn) bool {
	gone := true
	raw, err := c.SyscallConn()
	if err != nil {
		return gone
	}
	raw.Control(func(fd uintptr) {
		p := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLRDHUP}}
		_, err := unix.Poll(p, 0)
		for err == unix.EINTR {
			_, err = unix.Poll(p, 0)
		}
		gone = err != nil || p[0].Revents&(unix.POLLRDHUP|unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0
	})
	return gone
}

// send writes one answer. A descriptor given to it is closed here, sent or not.
func send(c *net.UnixConn, errno syscall.Errno, rest string, fd int) bool {
	var rights []byte
	if fd >= 0 {
		defer unix.Close(fd)
		if errno == 0 {
			rights = unix.UnixRights(fd)
		}
	}
	b := binary.LittleEndian.AppendUint32(nil, uint32(errno))
	if err := c.SetWriteDeadline(time.Now().Add(sendWait)); err != nil {
		return false
	}
	_, _, err := c.WriteMsgUnix(append(b, rest...), rights, nil)
	return err == nil
}

// confineOpener shuts this process into what the opener needs: reading and
// writing files below /dev, reading /proc and removing files in dir. Nothing
// runs, no TCP or UDP port is reached, and no process outside is signalled or
// reached over an abstract socket, as far as the kernel can do that. Device
// ioctls are not handled (handledFS): a right handled here and not granted at
// the open would make every ioctl on a passed descriptor fail.
func confineOpener(dir string) error {
	if kernelABI() < 1 {
		return errors.New("Landlock unavailable")
	}
	abi, _ := scopeABI()
	handled := handledFS
	if abi >= pathUnixABI {
		handled |= unixSet
	}
	args := []any{handled, landlock.AccessNetSet(ll.AccessNetConnectTCP | ll.AccessNetBindTCP |
		ll.AccessNetBindUDP | ll.AccessNetConnectSendUDP)}
	if abi >= abstractUnixABI {
		args = append(args, landlock.ScopedSet(ll.ScopeSignal|ll.ScopeAbstractUnixSocket))
	}
	cfg, err := landlock.NewConfig(args...)
	if err != nil {
		return err
	}
	// BestEffort leaves out what an older kernel does not have. This sets
	// no_new_privs as well.
	return cfg.BestEffort().Restrict(
		landlock.PathAccess(landlock.AccessFSSet(ll.AccessFSReadFile|ll.AccessFSWriteFile), "/dev"),
		landlock.PathAccess(readRights, "/proc"),
		landlock.PathAccess(landlock.AccessFSSet(ll.AccessFSRemoveFile), dir),
	)
}

// maxSocketPath is the longest path a unix socket can be bound to.
const maxSocketPath = 107

// startWait bounds each wait for a starting opener.
const startWait = 10 * time.Second

// openerConfig is what a starting opener is told over descriptor 3: a socket
// that it answers on with "ok" or with why it cannot serve.
type openerConfig struct {
	Patterns []openerPattern
	Socket   string // the path to listen on
	Secret   secret
	PID      int // the opener ends when this process has ended
}

type openerPattern struct {
	Dir, Name string
	Write     bool
}

// startOpener starts an opener for the patterns, with its socket in dir, and
// returns the value of CLAUSTRUM_DEVICES. It prints nothing: the caller does.
// The opener serves as long as the calling process lives, whatever program that
// process becomes.
func startOpener(ps []devPattern, dir string) (env string, err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	var name [8]byte
	config := openerConfig{PID: os.Getpid()}
	if _, err := rand.Read(name[:]); err != nil {
		return "", err
	}
	if _, err := rand.Read(config.Secret[:]); err != nil {
		return "", err
	}
	config.Socket = filepath.Join(dir, "dev-"+hex.EncodeToString(name[:])+".sock")
	if len(config.Socket) > maxSocketPath {
		return "", fmt.Errorf("the socket's path is longer than %d bytes: %s", maxSocketPath, config.Socket)
	}
	for _, p := range ps {
		config.Patterns = append(config.Patterns, openerPattern{p.dir, p.name, p.write})
	}
	message, err := json.Marshal(config)
	if err != nil {
		return "", err
	}

	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("starting the opener: %w", err)
	}
	ours, theirs := os.NewFile(uintptr(pair[0]), "opener"), os.NewFile(uintptr(pair[1]), "opener")
	defer ours.Close()
	wait := unix.NsecToTimeval(startWait.Nanoseconds())
	for _, option := range []int{unix.SO_RCVTIMEO, unix.SO_SNDTIMEO} {
		if err := unix.SetsockoptTimeval(pair[0], unix.SOL_SOCKET, option, &wait); err != nil {
			theirs.Close()
			return "", fmt.Errorf("starting the opener: %w", err)
		}
	}
	first := openerProcess(theirs)
	err = first.Start()
	theirs.Close()
	if err != nil {
		return "", fmt.Errorf("starting the opener: %w", err)
	}
	// It ends as soon as it has started the opener itself. Waited for, so that
	// the caller is left with no child.
	if err := first.Wait(); err != nil {
		if why, _ := io.ReadAll(io.LimitReader(ours, 4096)); len(why) > 0 {
			return "", fmt.Errorf("the opener: %s", why)
		}
		return "", fmt.Errorf("starting the opener: %w", err)
	}
	if _, err := ours.Write(message); err != nil {
		return "", fmt.Errorf("starting the opener: %w", err)
	}
	if err := unix.Shutdown(pair[0], unix.SHUT_WR); err != nil {
		return "", fmt.Errorf("starting the opener: %w", err)
	}
	reply, err := io.ReadAll(io.LimitReader(ours, 4096))
	switch {
	case err != nil:
		return "", fmt.Errorf("the opener did not answer: %w", err)
	case len(reply) == 0:
		return "", errors.New("the opener ended without answering")
	case string(reply) != openerReady:
		return "", fmt.Errorf("the opener: %s", reply)
	}
	return config.Socket + "#" + hex.EncodeToString(config.Secret[:]), nil
}

const openerReady = "ok\n"

// openerProcess is claustrum started anew as the opener, with config as its
// descriptor 3, /dev/null as its standard ones and an empty environment.
func openerProcess(config *os.File) *exec.Cmd {
	return &exec.Cmd{
		Path:       openerExe,
		Args:       []string{openerName, openerCommand},
		Env:        []string{},
		Dir:        "/",
		ExtraFiles: []*os.File{config},
	}
}

// openerMain is the process behind the private first argument claustrum-opener;
// what it needs comes over descriptor 3. It runs twice: the first one starts the
// second in a session of its own and ends, so that the opener is no child of the
// process that asked for it.
func openerMain() int {
	sid, err := unix.Getsid(0)
	if err != nil {
		return exitUsage
	}
	config := os.NewFile(3, "config")
	unix.CloseOnExec(3)
	if sid == os.Getpid() {
		if err := runOpener(config); err != nil {
			fmt.Fprint(config, err)
			return 1
		}
		return 0
	}
	// Known limit: where claustrum is pid 1 or a subreaper, the second process
	// still ends up its child, and so a child of what claustrum becomes.
	// What the caller of claustrum had open goes no further than here.
	err = unix.CloseRange(4, math.MaxUint32, unix.CLOSE_RANGE_CLOEXEC)
	if err == nil {
		second := openerProcess(config)
		second.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		err = second.Start()
	}
	if err != nil {
		fmt.Fprint(config, err)
		return 1
	}
	return 0
}

// nameProcess sets the command name that ps and top show, which would be "exe".
// It names the first thread, whichever one this runs on. Only a name: a failure
// is no reason not to serve.
func nameProcess(name string) {
	fd, err := unix.Open("/proc/self/comm", unix.O_WRONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer unix.Close(fd)
	unix.Write(fd, []byte(name))
}

// runOpener makes the socket, confines this process and serves until the process
// named in the config has ended, or until it is told to end.
func runOpener(config *os.File) error {
	nameProcess(openerComm)
	var c openerConfig
	if err := json.NewDecoder(config).Decode(&c); err != nil {
		return err
	}
	// Before there is a socket, so that none is left behind.
	told := make(chan os.Signal, 1)
	signal.Notify(told, unix.SIGTERM, unix.SIGINT, unix.SIGHUP)

	pidfd, err := unix.PidfdOpen(c.PID, 0)
	if err != nil {
		return fmt.Errorf("pidfd_open: %w", err)
	}
	probe, err := unix.Openat2(unix.AT_FDCWD, "/dev", &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return fmt.Errorf("openat2: %w", err)
	}
	unix.Close(probe)

	unix.Umask(0o177) // the socket is made with mode 0600
	l, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: c.Socket, Net: "unixpacket"})
	if err != nil {
		return err
	}
	l.SetUnlinkOnClose(false)
	var made unix.Stat_t
	if err := unix.Lstat(c.Socket, &made); err != nil {
		return err
	}
	// Removes the socket, but nothing that took its place. The listener stays
	// open meanwhile, so the socket's inode number cannot be another file's.
	defer func() {
		var now unix.Stat_t
		if unix.Lstat(c.Socket, &now) == nil && now.Dev == made.Dev && now.Ino == made.Ino {
			unix.Unlink(c.Socket)
		}
	}()
	if err := confineOpener(filepath.Dir(c.Socket)); err != nil {
		return fmt.Errorf("confining: %w", err)
	}

	var ps []devPattern
	for _, p := range c.Patterns {
		ps = append(ps, devPattern{dir: p.Dir, name: p.Name, write: p.Write})
	}
	go newOpener(ps, c.Secret).serve(l)

	ended := make(chan struct{})
	go func() {
		fds := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}
		for {
			// Any other failure ends the opener too.
			if _, err := unix.Poll(fds, -1); err != unix.EINTR {
				close(ended)
				return
			}
		}
	}()
	// Whoever asked for the opener is gone if this cannot be written.
	if _, err := io.WriteString(config, openerReady); err != nil {
		return nil
	}
	config.Close()
	select {
	case <-ended:
	case <-told:
	}
	return nil
}
