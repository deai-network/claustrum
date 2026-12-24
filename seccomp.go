package main

// The seccomp filter of --deny-tcp. Landlock's TCP rules see connect() on a TCP
// socket only; the filter refuses the other ways to the same server. It refuses
// with an errno, so that programs fall back, and never kills.
//
// Other ways considered, one by one:
//   - MPTCP and SMC sockets reach a TCP server: refused.
//   - TCP_ULP makes a TCP socket an SMC one on many kernels: refused.
//   - TCP fast open, io_uring, other calling conventions: refused.
//   - RDS over TCP connects from inside the kernel, to port 16385 only: refused.
//   - IPV6_ADDRFORM and a reconnect after AF_UNSPEC keep a TCP socket, whose
//     connect() Landlock checks: left alone.
//   - TCP_REPAIR needs CAP_NET_ADMIN over the socket's network namespace.
//   - sockmap and other BPF redirections need privileges to load.
//   - KCM and NBD take a socket that is already connected.
//   - AF_RXRPC runs over UDP, TIPC over Ethernet or UDP: not TCP.
//   - NFS, CIFS and 9p connect from the kernel only for a mount. They cannot be
//     mounted from a user namespace, so that needs real root.

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	protoSMC   = 256 // IPPROTO_SMC
	protoMPTCP = 262 // IPPROTO_MPTCP
	// MSG_FASTOPEN: send data, and the address, in the connection's first packet.
	sendFastOpen = 0x20000000
	// TCP_FASTOPEN_CONNECT: the same, set as a socket option.
	optFastOpenConnect = 30
	// TCP_ULP: a layer on a TCP socket, chosen by name; "smc" is one. The filter
	// cannot read the name, so kernel TLS goes too.
	optULP = 31
	// x86-64 has a second set of call numbers (x32) with this bit set.
	x32Bit = 0x40000000
)

// callNumbers are the numbers of the calls the filter looks at, in one of the
// conventions a program can enter the kernel by. 0 is "no such call".
type callNumbers struct {
	arch                                        uint32
	x32                                         bool // refuse the x32 numbers
	socket, sendto, sendmsg, sendmmsg, send     uint32
	setsockopt                                  uint32
	socketcall                                  uint32 // socket calls with their arguments in memory
	ioUringSetup, ioUringEnter, ioUringRegister uint32
}

// conventions lists, per GOARCH, the native convention and the 32-bit one.
var conventions = map[string][]callNumbers{
	"amd64": {
		{arch: unix.AUDIT_ARCH_X86_64, x32: true, socket: 41, sendto: 44, sendmsg: 46, sendmmsg: 307,
			setsockopt: 54, ioUringSetup: 425, ioUringEnter: 426, ioUringRegister: 427},
		{arch: unix.AUDIT_ARCH_I386, socket: 359, sendto: 369, sendmsg: 370, sendmmsg: 345,
			setsockopt: 366, socketcall: 102, ioUringSetup: 425, ioUringEnter: 426, ioUringRegister: 427},
	},
	"arm64": {
		{arch: unix.AUDIT_ARCH_AARCH64, socket: 198, sendto: 206, sendmsg: 211, sendmmsg: 269,
			setsockopt: 208, ioUringSetup: 425, ioUringEnter: 426, ioUringRegister: 427},
		{arch: unix.AUDIT_ARCH_ARM, socket: 281, sendto: 290, sendmsg: 296, sendmmsg: 374, send: 289,
			setsockopt: 294, ioUringSetup: 425, ioUringEnter: 426, ioUringRegister: 427},
	},
}

// Offsets in struct seccomp_data. An argument is 64 bits wide; the kernel reads
// an int from its low half, which comes first on these little-endian machines.
const (
	offNr   = 0
	offArch = 4
)

func offArg(i int) uint32 { return uint32(16 + 8*i) }

func load(off uint32) unix.SockFilter {
	return unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: off}
}

func jump(op uint16, k uint32, ifTrue, ifFalse uint8) unix.SockFilter {
	return unix.SockFilter{Code: unix.BPF_JMP | op | unix.BPF_K, K: k, Jt: ifTrue, Jf: ifFalse}
}

func ret(k uint32) unix.SockFilter { return unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: k} }

var allow = ret(unix.SECCOMP_RET_ALLOW)

func refuse(e syscall.Errno) unix.SockFilter { return ret(unix.SECCOMP_RET_ERRNO | uint32(e)) }

// block is the part of the filter for one convention. Every call it looks at
// ends in a return; any other call is allowed.
func (c callNumbers) block() []unix.SockFilter {
	prog := []unix.SockFilter{load(offNr)}
	if c.x32 {
		prog = append(prog, jump(unix.BPF_JGE, x32Bit, 0, 1), refuse(syscall.ENOSYS))
	}
	on := func(nr uint32, body ...unix.SockFilter) {
		if nr != 0 {
			prog = append(prog, jump(unix.BPF_JEQ, nr, 0, uint8(len(body))))
			prog = append(prog, body...)
		}
	}
	on(c.socket,
		load(offArg(0)),
		jump(unix.BPF_JEQ, unix.AF_SMC, 1, 0),
		jump(unix.BPF_JEQ, unix.AF_RDS, 0, 1),
		refuse(syscall.EAFNOSUPPORT),
		jump(unix.BPF_JEQ, unix.AF_INET, 2, 0),
		jump(unix.BPF_JEQ, unix.AF_INET6, 1, 0),
		allow,
		load(offArg(2)),
		jump(unix.BPF_JEQ, protoMPTCP, 1, 0),
		jump(unix.BPF_JEQ, protoSMC, 0, 1),
		refuse(syscall.EPROTONOSUPPORT),
		allow,
	)
	fastOpen := func(nr uint32, flagsArg int) {
		on(nr,
			load(offArg(flagsArg)),
			jump(unix.BPF_JSET, sendFastOpen, 0, 1),
			refuse(syscall.EOPNOTSUPP),
			allow,
		)
	}
	fastOpen(c.sendto, 3)
	fastOpen(c.send, 3)
	fastOpen(c.sendmsg, 2)
	fastOpen(c.sendmmsg, 3)
	on(c.setsockopt,
		load(offArg(1)),
		jump(unix.BPF_JEQ, unix.IPPROTO_TCP, 0, 5),
		load(offArg(2)),
		jump(unix.BPF_JEQ, optFastOpenConnect, 0, 1),
		refuse(syscall.EOPNOTSUPP),
		jump(unix.BPF_JEQ, optULP, 0, 1),
		refuse(syscall.ENOPROTOOPT), // what a kernel without such layers says
		allow,
	)
	// The filter cannot read socketcall's arguments, so all of it is refused.
	on(c.socketcall, refuse(syscall.ENOSYS))
	// io_uring connects and makes sockets without the calls above. A ring made
	// outside and handed in cannot be used either.
	on(c.ioUringSetup, refuse(syscall.ENOSYS))
	on(c.ioUringEnter, refuse(syscall.ENOSYS))
	on(c.ioUringRegister, refuse(syscall.ENOSYS))
	return append(prog, allow)
}

// buildFilter returns the filter for a machine of the given GOARCH. A call by a
// convention it does not know is refused.
func buildFilter(goarch string) ([]unix.SockFilter, error) {
	abis, ok := conventions[goarch]
	if !ok {
		return nil, fmt.Errorf("no filter for %s", goarch)
	}
	prog := []unix.SockFilter{load(offArch)}
	for _, c := range abis {
		b := c.block()
		prog = append(prog, jump(unix.BPF_JEQ, c.arch, 0, uint8(len(b))))
		prog = append(prog, b...)
	}
	return append(prog, refuse(syscall.ENOSYS)), nil
}

// seccompProbe says why the filter cannot be installed here, without changing
// anything. It is a variable so tests can simulate a kernel without seccomp.
var seccompProbe = func() error {
	if _, err := buildFilter(runtime.GOARCH); err != nil {
		return err
	}
	action := uint32(unix.SECCOMP_RET_ERRNO)
	if _, _, e := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_GET_ACTION_AVAIL, 0, uintptr(unsafe.Pointer(&action))); e != 0 {
		return fmt.Errorf("no seccomp filters: %w", e)
	}
	return nil
}

// installFilter puts the filter on every thread of the process (TSYNC): the Go
// runtime may run the exec on any of them. The command and its descendants
// inherit it, and no later filter of theirs can lift it.
func installFilter() error {
	prog, err := buildFilter(runtime.GOARCH)
	if err != nil {
		return err
	}
	fprog := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no_new_privs: %w", err)
	}
	tid, _, e := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER,
		unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&fprog)))
	if e != 0 {
		return fmt.Errorf("seccomp: %w", e)
	}
	if tid != 0 {
		return fmt.Errorf("seccomp: thread %d did not take the filter", tid)
	}
	return nil
}
