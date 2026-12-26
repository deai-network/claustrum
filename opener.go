package main

// The opener: a process outside the sandbox that opens matching devices. Not
// built yet.

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"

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
