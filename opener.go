package main

// The opener: a process outside the sandbox that opens matching devices. Not
// built yet.

import (
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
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
const maxWorkers = 32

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
	for {
		// No room for control messages: descriptors sent here are dropped.
		n, _, _, _, err := c.ReadMsgUnix(b, nil)
		if err != nil || n == 0 || !o.handle(c, b[:n]) {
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
		return o.open(o.ps, path, flags)
	}()
	return send(c, errno, "", fd)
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

// startOpener starts an opener for the patterns, with its socket in dir, and
// returns the value of CLAUSTRUM_DEVICES. It prints nothing: the caller does.
func startOpener(ps []devPattern, dir string) (env string, err error) {
	return "", errors.New("not built yet")
}

// openerMain is the process behind the private first argument claustrum-opener;
// what it needs comes over descriptor 3.
func openerMain() int {
	fmt.Fprintln(os.Stderr, "claustrum: claustrum-opener: not built yet")
	return exitUsage
}
