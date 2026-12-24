package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/landlock-lsm/go-landlock/landlock"
	"golang.org/x/sys/unix"
)

// Every listener here is started by the test, on a port the kernel picks.

// tcpServer listens with plain TCP (not MPTCP, Go's default for servers), as the
// databases do. Connections complete in the backlog; nothing accepts them.
func tcpServer(t *testing.T, network, addr string) string {
	t.Helper()
	var lc net.ListenConfig
	lc.SetMultipathTCP(false)
	l, err := lc.Listen(context.Background(), network, addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
}

type tcpServers struct{ v4, v6, free string }

func startTCP(t *testing.T) tcpServers {
	t.Helper()
	return tcpServers{
		v4:   tcpServer(t, "tcp4", "127.0.0.1:0"),
		v6:   tcpServer(t, "tcp6", "[::1]:0"),
		free: tcpServer(t, "tcp4", "127.0.0.1:0"),
	}
}

func (s tcpServers) deny() []string {
	return []string{"--deny-tcp", s.v4, "--deny-tcp", s.v6}
}

func requireNetRules(t *testing.T) {
	t.Helper()
	if a, _ := scopeABI(); a < 4 {
		t.Skip("Landlock ABI 4 needed; skipping")
	}
	if err := seccompProbe(); err != nil {
		t.Skip(err)
	}
}

// ways are the ways to a TCP server, and what a refused one answers.
func (s tcpServers) ways() (ops, refused []string) {
	for _, w := range [][2]string{
		{"c4:" + s.v4, "EACCES"},
		{"c6:" + s.v6, "EACCES"},
		{"mapped:" + s.v4, "EACCES"},
		{"child:" + s.v4, "child says c4:" + s.v4 + " EACCES"},
		{"mptcp:" + s.v4, "EPROTONOSUPPORT"},
		{"mptcp6:" + s.v6, "EPROTONOSUPPORT"},
		{"smc:" + s.v4, "EAFNOSUPPORT"},
		{"smcproto:" + s.v4, "EPROTONOSUPPORT"},
		{"sendto:" + s.v4, "EOPNOTSUPP"},
		{"sendmsg:" + s.v4, "EOPNOTSUPP"},
		{"sendmmsg:" + s.v4, "EOPNOTSUPP"},
		{"fastopt:" + s.v4, "EOPNOTSUPP"},
		{"uring:" + s.v4, "ENOSYS"},
		{"ulp:" + s.v4, "protocol not available"},
	} {
		ops, refused = append(ops, w[0]), append(refused, w[1])
	}
	return ops, refused
}

func TestDenyTCPRefusesEveryWay(t *testing.T) {
	requireNetRules(t)
	bin := buildBinary(t)
	s := startTCP(t)
	ops, refused := s.ways()
	// The control leaves SMC out: asking for such a socket makes the kernel load
	// its module.
	var control, open []string
	for _, op := range ops {
		want := "ok"
		switch name, port, _ := strings.Cut(op, ":"); name {
		case "smc", "smcproto":
			continue
		case "child":
			want = "child says c4:" + port + " ok"
		case "ulp": // what this kernel answers; no module is loaded for it
			fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := unix.SetsockoptString(fd, unix.IPPROTO_TCP, unix.TCP_ULP, "smc"); err != nil {
				want = errnoName(err.(unix.Errno))
			}
			unix.Close(fd)
		}
		control, open = append(control, op), append(open, want)
	}
	grants := selfGrants(t)
	// Control: every way gets through without the flag.
	check(t, helperCmd(t, bin, grants, control), "", results(control, open...)...)
	for _, mode := range []string{"best-effort", "strict"} {
		flags := append(append(append([]string{}, grants...), s.deny()...), "--deny-tcp-mode="+mode)
		check(t, helperCmd(t, bin, flags, ops), "", results(ops, refused...)...)
	}
}

func TestDenyTCPLeavesTheRest(t *testing.T) {
	requireNetRules(t)
	bin := buildBinary(t)
	s := startTCP(t)

	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	udpPort := strconv.Itoa(udp.LocalAddr().(*net.UDPAddr).Port)

	// A port nobody holds, denied too: binding it stays free.
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unused := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	l.Close()

	work := shortDir(t)
	mkdir(t, work, "a")
	mkdir(t, work, "b")
	if err := os.WriteFile(work+"/a/f", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	flags := append(append(selfGrants(t, work), s.deny()...), "--deny-tcp", unused, "--deny-tcp", udpPort)
	ops := []string{"c4:" + s.free, "serve-tcp:0", "bind:" + unused, "udp:" + udpPort,
		"link:" + work + "/a/f>" + work + "/b/l"}
	check(t, helperCmd(t, bin, flags, ops), "", results(ops, "ok", "ok", "ok", "ok", "ok")...)

	// UDP is not covered: the datagram did arrive.
	udp.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := udp.Read(make([]byte, 8)); err != nil || n != 1 {
		t.Errorf("udp: n=%d err=%v", n, err)
	}
}

// socketFile returns a new TCP socket, connected to port if it is not empty, as
// a file to hand to a child.
func socketFile(t *testing.T, proto int, port string) *os.File {
	t.Helper()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, proto)
	if err != nil {
		t.Fatal(err)
	}
	if port != "" {
		p, _ := strconv.Atoi(port)
		if err := unix.Connect(fd, v4(p)); err != nil {
			t.Fatal(err)
		}
	}
	f := os.NewFile(uintptr(fd), "socket")
	t.Cleanup(func() { f.Close() })
	return f
}

// What a socket handed in from outside can still do: the README names it.
func TestDenyTCPSocketsHandedIn(t *testing.T) {
	requireNetRules(t)
	bin := buildBinary(t)
	s := startTCP(t)
	flags := append(selfGrants(t), s.deny()...)
	for _, c := range []struct {
		name string
		file *os.File
		op   string
		want string
	}{
		{"connected before", socketFile(t, 0, s.v4), "fd-write:3", "ok"},
		{"unconnected TCP", socketFile(t, 0, ""), "fd-connect:" + s.v4, "EACCES"},
		{"unconnected MPTCP", socketFile(t, ipprotoMPTCP, ""), "fd-connect:" + s.v4, "ok"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cmd := helperCmd(t, bin, flags, []string{c.op})
			cmd.ExtraFiles = []*os.File{c.file}
			check(t, cmd, "", c.op+" "+c.want)
		})
	}
}

func TestDenyTCPNested(t *testing.T) {
	requireNetRules(t)
	bin := buildBinary(t)
	s := startTCP(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ops := []string{"c4:" + s.v4, "c4:" + s.free, "mptcp:" + s.free}
	// The outer one denies v4. An inner one without the flag, and one with it.
	outer := append(selfGrants(t), "--rox", filepath.Dir(bin), "--rw", "/dev", "--ro", "/proc", "--deny-tcp", s.v4)
	for _, c := range []struct {
		inner []string
		free  string
	}{
		{nil, "ok"},
		{[]string{"--deny-tcp", s.free, "--deny-tcp-mode=strict"}, "EACCES"},
	} {
		args := append(append([]string{}, outer...), "--", bin)
		args = append(append(args, selfGrants(t)...), c.inner...)
		args = append(append(args, "--", self), ops...)
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), helperEnv+"=1")
		check(t, cmd, "", results(ops, "EACCES", c.free, "EPROTONOSUPPORT")...)
	}
}

func TestDenyTCPNoFs(t *testing.T) {
	requireNetRules(t)
	bin := buildBinary(t)
	s := startTCP(t)
	work := shortDir(t)
	mkdir(t, work, "a")
	mkdir(t, work, "b")
	if err := os.WriteFile(work+"/a/f", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ops := []string{"c4:" + s.v4, "mptcp:" + s.v4, "c4:" + s.free, "link:" + work + "/a/f>" + work + "/b/l"}
	flags := []string{"--no-fs", "--deny-tcp", s.v4}
	check(t, helperCmd(t, bin, flags, ops), "", results(ops, "EACCES", "EPROTONOSUPPORT", "ok", "ok")...)
}

// helperAs runs the helper under claustrum in a child process that believes what
// fake says (see runEnv).
func helperAs(t *testing.T, fake string, flags, ops []string) (stdout, stderr string, code int) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, append(append(append([]string{}, flags...), "--", self), ops...)...)
	cmd.Env = append(os.Environ(), runEnv+"="+fake, helperEnv+"=1")
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.Run()
	return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
}

func TestDenyTCPWhereItCannotHold(t *testing.T) {
	s := startTCP(t)
	ops := []string{"c4:" + s.v4, "mptcp:" + s.v4}
	cases := []struct {
		fake, mode, stderr string
		code               int
		want               []string
	}{
		{"3", "strict", "claustrum: TCP port denial unavailable (Landlock ABI 3 < 4); refusing to run (strict)\n", exitNoLandlock, nil},
		{"3", "best-effort", "claustrum: TCP port denial unavailable (Landlock ABI 3 < 4); continuing without it\n", 0, []string{"ok", "ok"}},
		{"noseccomp", "strict", "claustrum: TCP port denial cannot be closed off (faked: no seccomp); refusing to run (strict)\n", exitNoLandlock, nil},
		{"noseccomp", "best-effort", "claustrum: MPTCP, TCP fast open, io_uring and 32-bit calls stay open beside the denied ports (faked: no seccomp); continuing without closing them\n", 0, []string{"EACCES", "ok"}},
	}
	for _, c := range cases {
		if c.fake == "noseccomp" {
			if a, _ := scopeABI(); a < 4 {
				continue
			}
		}
		flags := append(selfGrants(t), "--deny-tcp", s.v4, "--deny-tcp-mode="+c.mode)
		out, errOut, code := helperAs(t, c.fake, flags, ops)
		want := ""
		if c.want != nil {
			want = strings.Join(results(ops, c.want...), "\n") + "\n"
		}
		if code != c.code || errOut != c.stderr || out != want {
			t.Errorf("%s %s:\ncode %d want %d\nstderr %q\nwant   %q\nstdout %q\nwant   %q", c.fake, c.mode, code, c.code, errOut, c.stderr, out, want)
		}
	}
}

func TestDenyTCPUsage(t *testing.T) {
	for _, args := range [][]string{
		{"--deny-tcp", "0"},
		{"--deny-tcp", "65536"},
		{"--deny-tcp", "-1"},
		{"--deny-tcp", "http"},
		{"--deny-tcp", ""},
		{"--deny-tcp", "1", "--deny-tcp-mode=true"},
		{"--deny-tcp", "1", "--deny-tcp-mode=off"},
		{"--deny-tcp-mode=strict"}, // a mode with nothing to deny is a mistake
		{"--deny-tcp-mode"},
	} {
		args = append(append([]string{"--rox", "/usr", "--rox", "/bin", "--rox", "/lib", "--rox", "/lib64", "--best-effort"}, args...), "--", "/bin/true")
		if code := runClaustrum(t, "real", args...); code != exitUsage {
			t.Errorf("%v: exit=%d want %d", args, code, exitUsage)
		}
	}
}

// The filter is there with the flag and not without it.
func TestFilterOnlyWithDenyTCP(t *testing.T) {
	requireNetRules(t)
	bin := buildBinary(t)
	filters := func(flags ...string) int {
		args := append([]string{"--rox", "/usr", "--rox", "/bin", "--rox", "/lib", "--rox", "/lib64", "--ro", "/proc", "--best-effort"}, flags...)
		out, err := exec.Command(bin, append(args, "--", "grep", "Seccomp_filters:", "/proc/self/status")...).Output()
		if err != nil {
			t.Fatal(err)
		}
		n, err := strconv.Atoi(strings.Fields(string(out))[1])
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := filters()
	if got := filters("--scope-unix", "--scope-signals"); got != before {
		t.Errorf("without --deny-tcp: %d filters, %d before", got, before)
	}
	if got := filters("--deny-tcp", "1"); got != before+1 {
		t.Errorf("with --deny-tcp: %d filters, want %d", got, before+1)
	}
}

// Every port has its rule but the denied ones, the ends included.
func TestConnectRules(t *testing.T) {
	rules := connectRules([]uint16{65534, 1, 6379, 1})
	allowed := map[landlock.Rule]bool{}
	for _, r := range rules {
		allowed[r] = true
	}
	if len(rules) != 1<<16-3 || len(allowed) != len(rules) {
		t.Fatalf("%d rules, %d different", len(rules), len(allowed))
	}
	for port := range 1 << 16 {
		denied := port == 1 || port == 6379 || port == 65534
		if allowed[landlock.ConnectTCP(uint16(port))] == denied {
			t.Errorf("port %d: denied %v", port, denied)
		}
	}
}
