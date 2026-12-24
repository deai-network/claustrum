package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// runFilter evaluates the few BPF instructions the filter uses on one call.
func runFilter(t *testing.T, prog []unix.SockFilter, arch, nr uint32, args ...uint64) uint32 {
	t.Helper()
	var a uint32
	load := func(off uint32) uint32 {
		switch {
		case off == 0:
			return nr
		case off == 4:
			return arch
		case off >= 16 && off%8 == 0:
			if i := int(off-16) / 8; i < len(args) {
				return uint32(args[i])
			}
			return 0
		}
		t.Fatalf("load from offset %d", off)
		return 0
	}
	for pc := 0; pc < len(prog); pc++ {
		in := prog[pc]
		jump := func(cond bool) {
			if cond {
				pc += int(in.Jt)
			} else {
				pc += int(in.Jf)
			}
		}
		switch in.Code {
		case unix.BPF_LD | unix.BPF_W | unix.BPF_ABS:
			a = load(in.K)
		case unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K:
			jump(a == in.K)
		case unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K:
			jump(a >= in.K)
		case unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K:
			jump(a&in.K != 0)
		case unix.BPF_RET | unix.BPF_K:
			return in.K
		default:
			t.Fatalf("instruction %#x", in.Code)
		}
	}
	t.Fatal("filter ran off its end")
	return 0
}

func TestFilterProgram(t *testing.T) {
	const allow = unix.SECCOMP_RET_ALLOW
	errno := func(e syscall.Errno) uint32 { return unix.SECCOMP_RET_ERRNO | uint32(e) }
	type abi struct {
		arch                                                                uint32
		socket, connect, sendto, sendmsg, sendmmsg, setsockopt, uring, send uint32
	}
	x86_64 := abi{unix.AUDIT_ARCH_X86_64, 41, 42, 44, 46, 307, 54, 425, 0}
	i386 := abi{unix.AUDIT_ARCH_I386, 359, 362, 369, 370, 345, 366, 425, 0}
	aarch64 := abi{unix.AUDIT_ARCH_AARCH64, 198, 203, 206, 211, 269, 208, 425, 0}
	arm := abi{unix.AUDIT_ARCH_ARM, 281, 283, 290, 296, 374, 294, 425, 289}
	for goarch, abis := range map[string][]abi{"amd64": {x86_64, i386}, "arm64": {aarch64, arm}} {
		prog, err := buildFilter(goarch)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range abis {
			check := func(what string, want uint32, nr uint32, args ...uint64) {
				t.Helper()
				if got := runFilter(t, prog, a.arch, nr, args...); got != want {
					t.Errorf("%s arch %#x %s: %#x want %#x", goarch, a.arch, what, got, want)
				}
			}
			check("tcp socket", allow, a.socket, 2, 1, 0)
			check("tcp socket by number", allow, a.socket, 10, 1, 6)
			check("unix socket", allow, a.socket, 1, 1, 0)
			check("mptcp", errno(syscall.EPROTONOSUPPORT), a.socket, 2, 1, 262)
			check("mptcp6", errno(syscall.EPROTONOSUPPORT), a.socket, 10, 1, 262)
			check("mptcp, high bits", errno(syscall.EPROTONOSUPPORT), a.socket, 2, 1, 1<<32|262)
			check("netlink protocol 262", allow, a.socket, 16, 3, 262)
			check("smc family", errno(syscall.EAFNOSUPPORT), a.socket, 43, 1, 0)
			check("smc protocol", errno(syscall.EPROTONOSUPPORT), a.socket, 2, 1, 256)
			check("connect", allow, a.connect, 3, 0, 16)
			check("read", allow, 0, 0)
			fast := uint64(msgFastOpen | unix.MSG_NOSIGNAL)
			check("sendto", allow, a.sendto, 3, 0, 1, unix.MSG_NOSIGNAL)
			check("sendto fast", errno(syscall.EOPNOTSUPP), a.sendto, 3, 0, 1, fast)
			check("sendmsg", allow, a.sendmsg, 3, 0, 0)
			check("sendmsg fast", errno(syscall.EOPNOTSUPP), a.sendmsg, 3, 0, fast)
			check("sendmmsg", allow, a.sendmmsg, 3, 0, 1, 0)
			check("sendmmsg fast", errno(syscall.EOPNOTSUPP), a.sendmmsg, 3, 0, 1, fast)
			if a.send != 0 {
				check("send", allow, a.send, 3, 0, 1, unix.MSG_NOSIGNAL)
				check("send fast", errno(syscall.EOPNOTSUPP), a.send, 3, 0, 1, fast)
			}
			check("tcp ulp", errno(syscall.ENOPROTOOPT), a.setsockopt, 3, 6, 31)
			check("socket level 31", allow, a.setsockopt, 3, 1, 31)
			check("rds", errno(syscall.EAFNOSUPPORT), a.socket, 21, 5, 0)
			check("fastopen connect", errno(syscall.EOPNOTSUPP), a.setsockopt, 3, 6, 30)
			check("tcp nodelay", allow, a.setsockopt, 3, 6, 1)
			check("socket level 30", allow, a.setsockopt, 3, 1, 30)
			for nr := a.uring; nr < a.uring+3; nr++ {
				check("io_uring", errno(syscall.ENOSYS), nr)
			}
		}
		for what, c := range map[string][2]uint32{
			"i386 socketcall": {unix.AUDIT_ARCH_I386, 102},
			"x32 socket":      {unix.AUDIT_ARCH_X86_64, 0x40000000 + 41},
			"x32 getpid":      {unix.AUDIT_ARCH_X86_64, 0x40000000 + 39},
			"unknown arch":    {0x12345678, 1},
		} {
			if goarch != "amd64" && what != "unknown arch" {
				continue
			}
			if got := runFilter(t, prog, c[0], c[1]); got != errno(syscall.ENOSYS) {
				t.Errorf("%s %s: %#x", goarch, what, got)
			}
		}
	}
	if _, err := buildFilter("riscv64"); err == nil {
		t.Error("riscv64: no error")
	}
}

// Go moves goroutines between threads: the filter must be on all of them before
// the exec. Runs in a child, which keeps the filter to itself.
func TestFilterReachesEveryThread(t *testing.T) {
	if os.Getenv("CLAUSTRUM_TEST_THREADS") == "" {
		if err := seccompProbe(); err != nil {
			t.Skip(err)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestFilterReachesEveryThread$", "-test.v")
		cmd.Env = append(os.Environ(), "CLAUSTRUM_TEST_THREADS=1")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--- PASS") {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	// Threads that exist before the filter does.
	hold := make(chan struct{})
	defer close(hold)
	ready := make(chan struct{})
	for range 8 {
		go func() {
			runtime.LockOSThread()
			ready <- struct{}{}
			<-hold
		}()
		<-ready
	}
	if err := installFilter(); err != nil {
		t.Fatal(err)
	}
	tasks, err := filepath.Glob("/proc/self/task/*/status")
	if err != nil || len(tasks) < 9 {
		t.Fatalf("threads: %v %v", tasks, err)
	}
	for _, f := range tasks {
		b, err := os.ReadFile(f)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !strings.Contains(string(b), "Seccomp:\t2") {
			t.Errorf("%s has no filter (%v)", f, err)
		}
	}
}

// A 32-bit program enters the kernel by other numbers. It goes on running, and
// its ways to a socket are refused.
func TestDenyTCP32Bit(t *testing.T) {
	requireNetRules(t)
	if runtime.GOARCH != "amd64" {
		t.Skip("the 32-bit entry is tried on amd64 only")
	}
	dir := t.TempDir()
	src := `package main

import (
	"fmt"
	"syscall"
	"unsafe"
)

func main() {
	// socket(2) by its own i386 number, plain and MPTCP; then socketcall.
	for _, proto := range []uintptr{0, 262} {
		_, _, e := syscall.Syscall(359, 2, 1, proto)
		fmt.Println(int(e))
	}
	_, err := syscall.Socket(2, 1, 0)
	fmt.Println(err)
	// setsockopt(TCP_ULP), by its own number and through socketcall.
	fd, _, _ := syscall.Syscall(359, 2, 1, 0)
	name := []byte("smc\x00")
	ptr := uintptr(unsafe.Pointer(&name[0]))
	_, _, e := syscall.Syscall6(366, fd, 6, 31, ptr, 4, 0)
	fmt.Println(int(e))
	args := [5]uintptr{fd, 6, 31, ptr, 4}
	_, _, e = syscall.Syscall(102, 14, uintptr(unsafe.Pointer(&args)), 0)
	fmt.Println(int(e))
}
`
	os.WriteFile(dir+"/main.go", []byte(src), 0o644)
	os.WriteFile(dir+"/go.mod", []byte("module m\n\ngo 1.24\n"), 0o644)
	build := exec.Command("go", "build", "-o", "prog", ".")
	build.Dir = dir
	build.Env = append(os.Environ(), "GOARCH=386", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	control, err := exec.Command(dir + "/prog").Output()
	if errors.Is(err, syscall.ENOEXEC) {
		t.Skip("this kernel runs no 32-bit programs")
	}
	// Without the flag the option reaches the kernel: what it answers depends on
	// the kernel, but not the filter's ENOPROTOOPT or ENOSYS.
	lines := strings.Split(string(control), "\n")
	if err != nil || !strings.HasPrefix(string(control), "0\n0\n<nil>\n") || len(lines) != 6 || lines[3] == "92" || lines[4] == "38" {
		t.Fatalf("control: %q %v", control, err)
	}
	bin := buildBinary(t)
	out, err := exec.Command(bin, "--rox", dir, "--deny-tcp", "1", "--", dir+"/prog").CombinedOutput()
	if want := "0\n93\nfunction not implemented\n92\n38\n"; err != nil || string(out) != want {
		t.Fatalf("got %q want %q (%v)", out, want, err)
	}
}

// A program that makes a filter of its own (a browser does) goes on working, and
// an allowing filter of its own lifts nothing.
func TestDenyTCPWithAProgramsOwnFilter(t *testing.T) {
	requireNetRules(t)
	bin := buildBinary(t)
	s := startTCP(t)
	ops := []string{"ownfilter:0", "c4:" + s.free, "c4:" + s.v4, "mptcp:" + s.v4}
	check(t, helperCmd(t, bin, selfGrants(t), ops), "", results(ops, "ok", "ok", "ok", "ok")...)
	flags := append(selfGrants(t), "--deny-tcp", s.v4)
	check(t, helperCmd(t, bin, flags, ops), "", results(ops, "ok", "ok", "EACCES", "EPROTONOSUPPORT")...)
}
