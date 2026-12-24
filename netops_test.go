package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The network operations of helper (unix_test.go). Each takes a port on the
// loopback address and makes its own system calls, so that the Go runtime cannot
// choose another way to connect.

const (
	msgFastOpen        = 0x20000000
	tcpFastOpenConnect = 30
	ipprotoMPTCP       = 262
	ipprotoSMC         = 256
	afSMC              = 43
)

func v4(port int) unix.Sockaddr {
	return &unix.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}
}

func v6(port int) unix.Sockaddr {
	return &unix.SockaddrInet6{Port: port, Addr: [16]byte{15: 1}}
}

func mapped(port int) unix.Sockaddr {
	return &unix.SockaddrInet6{Port: port, Addr: [16]byte{10: 0xff, 11: 0xff, 12: 127, 15: 1}}
}

func netOp(name, arg string) error {
	port, err := strconv.Atoi(arg)
	if err != nil {
		return fmt.Errorf("unknown operation %s:%s", name, arg)
	}
	switch name {
	case "c4":
		return connectVia(unix.AF_INET, 0, v4(port))
	case "c6":
		return connectVia(unix.AF_INET6, 0, v6(port))
	case "mapped":
		return connectVia(unix.AF_INET6, 0, mapped(port))
	case "mptcp":
		return connectVia(unix.AF_INET, ipprotoMPTCP, v4(port))
	case "mptcp6":
		return connectVia(unix.AF_INET6, ipprotoMPTCP, v6(port))
	case "smc": // SMC falls back to TCP when the server does not speak it
		return connectVia(afSMC, 0, v4(port))
	case "smcproto":
		return connectVia(unix.AF_INET, ipprotoSMC, v4(port))
	case "sendto", "sendmsg", "sendmmsg", "fastopt":
		return fastOpen(name, port)
	case "ulp": // turns a TCP socket into an SMC one where the kernel has that
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
		if err != nil {
			return err
		}
		defer unix.Close(fd)
		if err := unix.SetsockoptString(fd, unix.IPPROTO_TCP, unix.TCP_ULP, "smc"); err != nil {
			return err
		}
		return unix.Connect(fd, v4(port))
	case "uring":
		return uringConnect(port)
	case "ownfilter": // an allow-all filter, on this and every thread
		prog := []unix.SockFilter{allow}
		fprog := unix.SockFprog{Len: 1, Filter: &prog[0]}
		runtime.LockOSThread()
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			return err
		}
		if _, _, e := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&fprog))); e != 0 {
			return e
		}
		return nil
	case "udp":
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			return err
		}
		defer unix.Close(fd)
		return unix.Sendto(fd, []byte("x"), 0, v4(port))
	case "bind": // binding and listening on a port
		l, err := net.Listen("tcp", "127.0.0.1:"+arg)
		if err != nil {
			return err
		}
		return l.Close()
	case "serve-tcp": // a server of the program's own, on the port it is given
		l, err := net.Listen("tcp", "127.0.0.1:"+arg)
		if err != nil {
			return err
		}
		defer l.Close()
		return connectVia(unix.AF_INET, 0, v4(l.Addr().(*net.TCPAddr).Port))
	case "fd-connect": // connect the unconnected socket handed in as descriptor <port arg 2>
		return unix.Connect(3, v4(port))
	case "fd-write": // write to the connected socket handed in
		_, err := unix.Write(port, []byte("x"))
		return err
	case "child": // a child in a session of its own
		self, err := os.Executable()
		if err != nil {
			return err
		}
		cmd := exec.Command(self, "c4:"+arg)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		out, err := cmd.Output()
		if err != nil {
			return err
		}
		return fmt.Errorf("child says %s", strings.TrimSpace(string(out)))
	}
	return fmt.Errorf("unknown operation %s", name)
}

func connectVia(family, proto int, to unix.Sockaddr) error {
	fd, err := unix.Socket(family, unix.SOCK_STREAM, proto)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if family == afSMC { // x/sys has no SMC address type: it takes sockaddr_in
		a := to.(*unix.SockaddrInet4)
		raw := unix.RawSockaddrInet4{Family: unix.AF_INET, Addr: a.Addr}
		p := (*[2]byte)(unsafe.Pointer(&raw.Port))
		p[0], p[1] = byte(a.Port>>8), byte(a.Port)
		if _, _, e := unix.Syscall(unix.SYS_CONNECT, uintptr(fd), uintptr(unsafe.Pointer(&raw)), unsafe.Sizeof(raw)); e != 0 {
			return e
		}
	} else if err := unix.Connect(fd, to); err != nil {
		return err
	}
	_, err = unix.Write(fd, []byte("x"))
	return err
}

// fastOpen connects by sending: the address goes with the data.
func fastOpen(how string, port int) error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	data := []byte("x")
	switch how {
	case "sendto":
		return unix.Sendto(fd, data, msgFastOpen, v4(port))
	case "sendmsg":
		return unix.Sendmsg(fd, data, nil, v4(port), msgFastOpen)
	case "sendmmsg":
		raw := unix.RawSockaddrInet4{Family: unix.AF_INET, Addr: [4]byte{127, 0, 0, 1}}
		p := (*[2]byte)(unsafe.Pointer(&raw.Port))
		p[0], p[1] = byte(port>>8), byte(port)
		iov := unix.Iovec{Base: &data[0]}
		iov.SetLen(len(data))
		msg := struct {
			hdr unix.Msghdr
			n   uint32
		}{hdr: unix.Msghdr{Name: (*byte)(unsafe.Pointer(&raw)), Namelen: uint32(unsafe.Sizeof(raw)), Iov: &iov}}
		msg.hdr.SetIovlen(1)
		_, _, e := unix.Syscall6(unix.SYS_SENDMMSG, uintptr(fd), uintptr(unsafe.Pointer(&msg)), 1, msgFastOpen, 0, 0)
		if e != 0 {
			return e
		}
		return nil
	default: // fastopt: connect() returns at once, the first write connects
		if err := unix.SetsockoptInt(fd, unix.IPPROTO_TCP, tcpFastOpenConnect, 1); err != nil {
			return err
		}
		if err := unix.Connect(fd, v4(port)); err != nil {
			return err
		}
		_, err := unix.Write(fd, data)
		return err
	}
}

// uringConnect makes the connection with io_uring's IORING_OP_CONNECT.
func uringConnect(port int) error {
	runtime.LockOSThread()
	var p struct {
		sqEntries, cqEntries, flags, sqCPU, sqIdle, features, wqFd uint32
		resv                                                       [3]uint32
		sqOff                                                      struct {
			head, tail, mask, entries, flags, dropped, array, resv1 uint32
			userAddr                                                uint64
		}
		cqOff struct {
			head, tail, mask, entries, overflow, cqes, flags, resv1 uint32
			userAddr                                                uint64
		}
	}
	r, _, e := unix.Syscall(unix.SYS_IO_URING_SETUP, 1, uintptr(unsafe.Pointer(&p)), 0)
	if e != 0 {
		return e
	}
	ring := int(r)
	defer unix.Close(ring)
	mmap := func(off int64, size int) ([]byte, error) {
		return unix.Mmap(ring, off, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	}
	sq, err := mmap(0, int(p.sqOff.array+4*p.sqEntries))
	if err != nil {
		return err
	}
	cq, err := mmap(0x8000000, int(p.cqOff.cqes+16*p.cqEntries))
	if err != nil {
		return err
	}
	sqes, err := mmap(0x10000000, int(64*p.sqEntries))
	if err != nil {
		return err
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	raw := &unix.RawSockaddrInet4{Family: unix.AF_INET, Addr: [4]byte{127, 0, 0, 1}}
	b := (*[2]byte)(unsafe.Pointer(&raw.Port))
	b[0], b[1] = byte(port>>8), byte(port)
	var pin runtime.Pinner
	pin.Pin(raw)
	defer pin.Unpin()
	const opConnect = 16
	sqes[0] = opConnect
	*(*int32)(unsafe.Pointer(&sqes[4])) = int32(fd)
	*(*uint64)(unsafe.Pointer(&sqes[8])) = uint64(unsafe.Sizeof(*raw)) // off: address length
	*(*uint64)(unsafe.Pointer(&sqes[16])) = uint64(uintptr(unsafe.Pointer(raw)))
	*(*uint32)(unsafe.Pointer(&sq[p.sqOff.array])) = 0
	*(*uint32)(unsafe.Pointer(&sq[p.sqOff.tail])) = 1
	const getEvents = 1
	if _, _, e := unix.Syscall6(unix.SYS_IO_URING_ENTER, uintptr(ring), 1, 1, getEvents, 0, 0); e != 0 {
		return e
	}
	if res := *(*int32)(unsafe.Pointer(&cq[p.cqOff.cqes+8])); res < 0 {
		return syscall.Errno(-res)
	}
	_, err = unix.Write(fd, []byte("x"))
	return err
}
