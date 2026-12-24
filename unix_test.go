package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// The test binary doubles as the program inside the sandbox (helperEnv) and as
// claustrum itself (runEnv): "real" for the running kernel, or a number for the
// Landlock ABI it is to believe it runs on.
//
// Tests never call run() in the test process: when it goes through, it execs the
// command in place of the tests, and "go test" would report ok.
const (
	helperEnv = "CLAUSTRUM_TEST_HELPER"
	runEnv    = "CLAUSTRUM_TEST_RUN"
)

func TestMain(m *testing.M) {
	if v := os.Getenv(runEnv); v != "" {
		switch v {
		case "real":
		case "noseccomp":
			seccompProbe = func() error { return errors.New("faked: no seccomp") }
		default:
			abi, err := strconv.Atoi(v)
			if err != nil {
				panic(err)
			}
			scopeABI = func() (int, bool) { return abi, false }
		}
		os.Unsetenv(runEnv)
		os.Exit(run(os.Args[1:]))
	}
	if os.Getenv(helperEnv) != "" {
		helper(os.Args[1:])
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// helper carries out its arguments, "op:arg", one result line each.
func helper(ops []string) {
	stdin := bufio.NewReader(os.Stdin)
	for _, op := range ops {
		name, arg, _ := strings.Cut(op, ":")
		var err error
		switch name {
		case "dial": // a stream socket; "@name" is an abstract one
			err = dial("unix", arg)
		case "send": // a datagram socket
			err = dial("unixgram", arg)
		case "serve": // listen here, inside the sandbox, and connect to it
			var l net.Listener
			if l, err = net.Listen("unix", arg); err == nil {
				err = dial("unix", arg)
				l.Close()
			}
		default:
			err = netOp(name, arg)
		case "wait": // until the test writes a line
			fmt.Println("waiting")
			_, err = stdin.ReadString('\n')
		case "link", "rename":
			from, to, _ := strings.Cut(arg, ">")
			if name == "link" {
				err = os.Link(from, to)
			} else {
				err = os.Rename(from, to)
			}
		}
		var errno syscall.Errno
		switch {
		case err == nil:
			fmt.Printf("%s ok\n", op)
		case errors.As(err, &errno):
			fmt.Printf("%s %s\n", op, errnoName(errno))
		default:
			fmt.Printf("%s %v\n", op, err)
		}
	}
}

func dial(network, addr string) error {
	c, err := net.Dial(network, addr)
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Write([]byte("x"))
	return err
}

func errnoName(e syscall.Errno) string {
	switch e {
	case syscall.EACCES:
		return "EACCES"
	case syscall.EPERM:
		return "EPERM"
	case syscall.EXDEV:
		return "EXDEV"
	case syscall.ECONNREFUSED:
		return "ECONNREFUSED"
	case syscall.ENOSYS:
		return "ENOSYS"
	case syscall.EPROTONOSUPPORT:
		return "EPROTONOSUPPORT"
	case syscall.EAFNOSUPPORT:
		return "EAFNOSUPPORT"
	case syscall.EOPNOTSUPP:
		return "EOPNOTSUPP"
	}
	return e.Error()
}

// runClaustrum calls run(args) in a child process and returns its exit code. abi
// is as for runEnv.
func runClaustrum(t *testing.T, abi string, args ...string) int {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, args...)
	cmd.Env = append(os.Environ(), runEnv+"="+abi)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	t.Logf("%v: %s", args, out)
	return cmd.ProcessState.ExitCode()
}

// shortDir is a temporary directory short enough for a socket path.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "u")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func mkdir(t *testing.T, parts ...string) string {
	t.Helper()
	d := filepath.Join(parts...)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	return d
}

// listen starts a stream server outside the sandbox. A connection completes in
// the listen backlog, so nothing needs to accept it.
func listen(t *testing.T, addr string) net.Listener {
	t.Helper()
	l, err := net.Listen("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func listenDatagram(t *testing.T, addr string) {
	t.Helper()
	c, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: addr, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
}

func abstractName(t *testing.T) string {
	return fmt.Sprintf("@claustrum-test-%d-%s", os.Getpid(), t.Name())
}

func requireUnixABI(t *testing.T, min int) {
	t.Helper()
	if a, _ := scopeABI(); a < min {
		t.Skipf("Landlock ABI %d needed; skipping", min)
	}
}

// selfGrants lets the sandboxed helper (this test binary) run, with writable
// directories.
func selfGrants(t *testing.T, writable ...string) []string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"--best-effort", "--abi-min", "1",
		"--rox", "/usr", "--rox", "/bin", "--rox", "/lib", "--rox", "/lib64",
		"--rox", filepath.Dir(self), "--rw", "/dev/null"}
	for _, w := range writable {
		args = append(args, "--rwx", w)
	}
	return args
}

// helperCmd is "claustrum <flags> -- <this binary> <ops>".
func helperCmd(t *testing.T, bin string, flags []string, ops []string) *exec.Cmd {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := append(append(append([]string{}, flags...), "--", self), ops...)
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	return cmd
}

// check runs cmd and compares what the helper printed, and claustrum's stderr.
func check(t *testing.T, cmd *exec.Cmd, wantStderr string, want ...string) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("%v: %v\nstdout: %s\nstderr: %s", cmd.Args, err, out.String(), errOut.String())
	}
	if got, w := out.String(), strings.Join(want, "\n")+"\n"; got != w {
		t.Errorf("%v:\ngot:\n%swant:\n%s", cmd.Args, got, w)
	}
	if errOut.String() != wantStderr {
		t.Errorf("%v: stderr %q want %q", cmd.Args, errOut.String(), wantStderr)
	}
}

type outsideServers struct {
	dir, stream, datagram, abstract string
}

func startOutside(t *testing.T) outsideServers {
	t.Helper()
	d := shortDir(t)
	s := outsideServers{dir: d, stream: d + "/s", datagram: d + "/d", abstract: abstractName(t)}
	listen(t, s.stream)
	listenDatagram(t, s.datagram)
	listen(t, s.abstract)
	return s
}

func (s outsideServers) ops() []string {
	return []string{"dial:" + s.stream, "send:" + s.datagram, "dial:" + s.abstract}
}

func results(ops []string, res ...string) []string {
	out := make([]string, len(ops))
	for i, op := range ops {
		out[i] = op + " " + res[i]
	}
	return out
}

func TestScopeUnixFlagParsing(t *testing.T) {
	cases := []struct {
		args []string
		want scopeMode
		bad  bool
	}{
		{args: nil, want: scopeOff},
		{args: []string{"--scope-unix"}, want: scopeBestEffort},
		{args: []string{"--scope-unix=best-effort"}, want: scopeBestEffort},
		{args: []string{"--scope-unix=strict", "--scope-unix"}, want: scopeStrict},
		{args: []string{"--scope-unix=bogus"}, bad: true},
	}
	for _, c := range cases {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(&bytes.Buffer{})
		var m scopeMode
		fs.Var((*scopeFlag)(&m), "scope-unix", "")
		err := fs.Parse(append(c.args, "--", "x"))
		if c.bad {
			if err == nil {
				t.Errorf("%v: expected error", c.args)
			}
			continue
		}
		if err != nil || m != c.want {
			t.Errorf("%v: got mode=%v err=%v, want %v", c.args, m, err, c.want)
		}
	}
}

func TestScopeUnixTrueRefused(t *testing.T) {
	for _, v := range []string{"true", "false", "1", ""} {
		if code := runClaustrum(t, "real", "--scope-unix="+v, "--", "/bin/true"); code != exitUsage {
			t.Errorf("--scope-unix=%q: exit=%d want %d", v, code, exitUsage)
		}
	}
}

func TestPlanUnix(t *testing.T) {
	const (
		noPath5     = "claustrum: unix path socket scoping unavailable (Landlock ABI 5 < 9); continuing without it\n"
		noAbstract5 = "claustrum: abstract unix socket scoping unavailable (Landlock ABI 5 < 6); continuing without it\n"
		noPath8     = "claustrum: unix path socket scoping unavailable (Landlock ABI 8 < 9); continuing without it\n"
		refused8    = "claustrum: unix path socket scoping unavailable (Landlock ABI 8 < 9); refusing to run (strict)\n"
		refused0    = "claustrum: unix path socket scoping unavailable (Landlock ABI 0 < 9); refusing to run (strict)\n" +
			"claustrum: abstract unix socket scoping unavailable (Landlock ABI 0 < 6); refusing to run (strict)\n"
		unfixed = "claustrum: unix path socket scoping unavailable (Landlock ABI 6 without the signal-scoping fix); continuing without it\n" +
			"claustrum: abstract unix socket scoping unavailable (Landlock ABI 6 without the signal-scoping fix); continuing without it\n"
	)
	cases := []struct {
		mode           scopeMode
		abi            int
		unfixed        bool
		path, abstract bool
		code           int
		out            string
	}{
		{mode: scopeOff, abi: 11},
		{mode: scopeBestEffort, abi: 9, path: true, abstract: true},
		{mode: scopeStrict, abi: 9, path: true, abstract: true},
		{mode: scopeBestEffort, abi: 8, abstract: true, out: noPath8},
		{mode: scopeBestEffort, abi: 6, abstract: true, out: strings.Replace(noPath8, "ABI 8", "ABI 6", 1)},
		{mode: scopeBestEffort, abi: 5, out: noPath5 + noAbstract5},
		{mode: scopeBestEffort, abi: 5, unfixed: true, out: unfixed},
		{mode: scopeStrict, abi: 8, code: exitNoLandlock, out: refused8},
		{mode: scopeStrict, abi: 0, code: exitNoLandlock, out: refused0},
	}
	for _, c := range cases {
		var buf bytes.Buffer
		path, abstract, code := planUnix(c.mode, c.abi, c.unfixed, &buf)
		if path != c.path || abstract != c.abstract || code != c.code || buf.String() != c.out {
			t.Errorf("planUnix(%v,%d,%v) = %v,%v,%d %q; want %v,%v,%d %q",
				c.mode, c.abi, c.unfixed, path, abstract, code, buf.String(), c.path, c.abstract, c.code, c.out)
		}
	}
}

func TestStrictUnixOnOldABIRefuses(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	for _, args := range [][]string{
		{"--best-effort", "--rox", "/usr", "--rw", filepath.Dir(marker), "--scope-unix=strict"},
		{"--no-fs", "--scope-unix=strict"},
	} {
		if code := runClaustrum(t, "8", append(args, "--", "/bin/touch", marker)...); code != exitNoLandlock {
			t.Fatalf("%v: exit=%d want %d", args, code, exitNoLandlock)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("command ran despite strict refusal")
		}
	}
}

// Without the new flags nothing changes: path rules alone do not stop a
// connection to a unix socket.
func TestWithoutScopeUnixSocketsStayReachable(t *testing.T) {
	requireLandlock(t)
	bin := buildBinary(t)
	s := startOutside(t)
	for _, extra := range [][]string{nil, {"--unix", s.stream}, {"--scope-signals"}} {
		check(t, helperCmd(t, bin, append(selfGrants(t), extra...), s.ops()), "",
			results(s.ops(), "ok", "ok", "ok")...)
	}
}

func TestScopeUnixDeniesOutsideSockets(t *testing.T) {
	requireUnixABI(t, 9)
	bin := buildBinary(t)
	s := startOutside(t)
	// A writable grant on the socket's folder does not open the socket.
	for _, extra := range [][]string{{"--scope-unix"}, {"--scope-unix=strict", "--scope-signals=strict"}} {
		check(t, helperCmd(t, bin, append(selfGrants(t, s.dir), extra...), s.ops()), "",
			results(s.ops(), "EACCES", "EACCES", "EPERM")...)
	}
}

func TestScopeUnixKeepsSocketsMadeInside(t *testing.T) {
	requireUnixABI(t, 9)
	bin := buildBinary(t)
	d := shortDir(t)
	ops := []string{"serve:" + d + "/in", "serve:" + abstractName(t)}
	check(t, helperCmd(t, bin, append(selfGrants(t, d), "--scope-unix=strict"), ops), "",
		results(ops, "ok", "ok")...)
}

func TestUnixAllowsAFolderOrOneSocket(t *testing.T) {
	requireUnixABI(t, 9)
	bin := buildBinary(t)
	d := shortDir(t)
	a, b := mkdir(t, d, "a"), mkdir(t, d, "b")
	listen(t, a+"/s")
	listenDatagram(t, a+"/d")
	listen(t, b+"/s")
	ops := []string{"dial:" + a + "/s", "send:" + a + "/d", "dial:" + b + "/s"}

	flags := append(selfGrants(t), "--scope-unix", "--unix", a)
	check(t, helperCmd(t, bin, flags, ops), "", results(ops, "ok", "ok", "EACCES")...)

	flags = append(selfGrants(t), "--scope-unix", "--unix", a+"/s", "--unix", b+"/s")
	check(t, helperCmd(t, bin, flags, ops), "", results(ops, "ok", "EACCES", "ok")...)
}

func TestUnixMissingPathIsIgnored(t *testing.T) {
	requireUnixABI(t, 9)
	bin := buildBinary(t)
	s := startOutside(t)
	flags := append(selfGrants(t), "--scope-unix=strict", "--unix", s.dir+"/nope")
	check(t, helperCmd(t, bin, flags, []string{"dial:" + s.stream}), "",
		"dial:"+s.stream+" EACCES")
}

// A symlink inside an allowed folder does not open its target; a symlink given
// to --unix grants its target, as with the other path flags.
func TestUnixAndSymlinks(t *testing.T) {
	requireUnixABI(t, 9)
	bin := buildBinary(t)
	d := shortDir(t)
	allowed, other := mkdir(t, d, "a"), mkdir(t, d, "o")
	listen(t, other+"/s")
	if err := os.Symlink(other+"/s", allowed+"/link"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, d+"/dirlink"); err != nil {
		t.Fatal(err)
	}
	op := []string{"dial:" + allowed + "/link"}
	check(t, helperCmd(t, bin, append(selfGrants(t), "--scope-unix", "--unix", allowed), op), "",
		results(op, "EACCES")...)
	op = []string{"dial:" + other + "/s"}
	check(t, helperCmd(t, bin, append(selfGrants(t), "--scope-unix", "--unix", d+"/dirlink"), op), "",
		results(op, "ok")...)
}

// A grant holds the file or folder that was there at the start: a server that
// makes its socket again stays reachable through a folder grant only.
func TestUnixSocketReplacedAfterStart(t *testing.T) {
	requireUnixABI(t, 9)
	bin := buildBinary(t)
	for _, c := range []struct {
		name, want string
		grant      func(dir string) string
	}{
		{"folder", "ok", func(dir string) string { return dir }},
		{"socket file", "EACCES", func(dir string) string { return dir + "/s" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := shortDir(t)
			first := listen(t, d+"/s")
			op := "dial:" + d + "/s"
			cmd := helperCmd(t, bin, append(selfGrants(t), "--scope-unix", "--unix", c.grant(d)),
				[]string{op, "wait", op})
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			r := bufio.NewReader(stdout)
			for _, want := range []string{op + " ok\n", "waiting\n"} {
				if line, _ := r.ReadString('\n'); line != want {
					t.Fatalf("got %q want %q", line, want)
				}
			}
			first.Close()
			listen(t, d+"/s")
			io.WriteString(stdin, "go\n")
			rest, _ := io.ReadAll(r)
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			if want := "wait ok\n" + op + " " + c.want + "\n"; string(rest) != want {
				t.Errorf("got %q want %q", rest, want)
			}
		})
	}
}

// Renames and links between folders keep working. The kernel refuses (EXDEV) to
// move or link a file from a folder without --unix into one with it, since the
// file would gain a right: a documented limit.
func TestScopeUnixRenamesAndLinks(t *testing.T) {
	requireUnixABI(t, 9)
	bin := buildBinary(t)
	for _, noFS := range []bool{false, true} {
		t.Run(fmt.Sprintf("no-fs=%v", noFS), func(t *testing.T) {
			d := shortDir(t)
			a, b, u := mkdir(t, d, "a"), mkdir(t, d, "b"), mkdir(t, d, "u")
			for _, f := range []string{a + "/f", u + "/g"} {
				if err := os.WriteFile(f, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			flags := selfGrants(t, d)
			if noFS {
				flags = []string{"--no-fs"}
			}
			flags = append(flags, "--scope-unix=strict", "--scope-signals=strict", "--unix", u)
			ops := []string{
				"link:" + a + "/f>" + b + "/l", "rename:" + b + "/l>" + a + "/l",
				"link:" + a + "/f>" + u + "/x", "rename:" + a + "/f>" + u + "/x",
				"rename:" + u + "/g>" + a + "/g",
			}
			check(t, helperCmd(t, bin, flags, ops), "",
				results(ops, "ok", "ok", "EXDEV", "EXDEV", "ok")...)
		})
	}
}

func TestNoFsScopeUnix(t *testing.T) {
	requireUnixABI(t, 9)
	bin := buildBinary(t)
	s := startOutside(t)
	check(t, helperCmd(t, bin, []string{"--no-fs", "--scope-unix=strict"}, s.ops()), "",
		results(s.ops(), "EACCES", "EACCES", "EPERM")...)
	check(t, helperCmd(t, bin, []string{"--no-fs", "--scope-unix", "--unix", s.dir}, s.ops()), "",
		results(s.ops(), "ok", "ok", "EPERM")...)
	// The filesystem stays unrestricted.
	f := filepath.Join(t.TempDir(), "f")
	out, err := exec.Command(bin, "--no-fs", "--scope-unix", "--",
		"sh", "-c", `echo hi > "$1" && cat "$1" && rm "$1"`, "sh", f).CombinedOutput()
	if err != nil || string(out) != "hi\n" {
		t.Fatalf("filesystem should be unrestricted: err=%v out=%s", err, out)
	}
}

// Older kernels, faked: the real restriction code runs with a lower ABI.
func TestScopeUnixOnAFakedOlderKernel(t *testing.T) {
	requireUnixABI(t, 9)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s := startOutside(t)
	path := func(abi int) string {
		return fmt.Sprintf("claustrum: unix path socket scoping unavailable (Landlock ABI %d < 9); continuing without it\n", abi)
	}
	for _, c := range []struct {
		abi      int
		stderr   string
		abstract string
	}{
		{8, path(8), "EPERM"},
		{6, path(6), "EPERM"},
		{5, path(5) + "claustrum: abstract unix socket scoping unavailable (Landlock ABI 5 < 6); continuing without it\n", "ok"},
	} {
		// Without --best-effort too: the two are independent.
		for _, grants := range [][]string{selfGrants(t), selfGrants(t)[1:], {"--no-fs"}} {
			flags := append(append([]string{}, grants...), "--scope-unix", "--unix", s.dir+"/s")
			cmd := helperCmd(t, self, flags, s.ops())
			cmd.Env = append(cmd.Env, runEnv+"="+strconv.Itoa(c.abi))
			check(t, cmd, c.stderr, results(s.ops(), "ok", "ok", c.abstract)...)
		}
	}
}

// Under --no-fs, a kernel with the abstract part only must not end up with a
// layer of scopes alone: such a layer refuses links between directories.
func TestNoFsScopeUnixOnAFakedOlderKernelKeepsLinks(t *testing.T) {
	requireUnixABI(t, 9)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, abi := range []int{8, 6} {
		for _, extra := range [][]string{nil, {"--scope-signals"}} {
			d := shortDir(t)
			a, b := mkdir(t, d, "a"), mkdir(t, d, "b")
			if err := os.WriteFile(a+"/f", nil, 0o644); err != nil {
				t.Fatal(err)
			}
			ops := []string{"link:" + a + "/f>" + b + "/l", "rename:" + b + "/l>" + a + "/l"}
			cmd := helperCmd(t, self, append([]string{"--no-fs", "--scope-unix"}, extra...), ops)
			cmd.Env = append(cmd.Env, runEnv+"="+strconv.Itoa(abi))
			check(t, cmd, fmt.Sprintf("claustrum: unix path socket scoping unavailable (Landlock ABI %d < 9); continuing without it\n", abi),
				results(ops, "ok", "ok")...)
		}
	}
}

// No form of --no-fs may refuse a link or rename between directories, whatever
// the kernel: v0.2.1 did with --scope-signals.
func TestNoFsKeepsLinksWithAnyScope(t *testing.T) {
	requireUnixABI(t, 9)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, abi := range []int{11, 9, 8, 6, 5} {
		for _, scopes := range [][]string{
			{"--scope-signals"},
			{"--scope-unix"},
			{"--scope-signals", "--scope-unix"},
		} {
			d := shortDir(t)
			a, b := mkdir(t, d, "a"), mkdir(t, d, "b")
			if err := os.WriteFile(a+"/f", nil, 0o644); err != nil {
				t.Fatal(err)
			}
			ops := []string{"link:" + a + "/f>" + b + "/l", "rename:" + b + "/l>" + a + "/l"}
			var out bytes.Buffer
			cmd := helperCmd(t, self, append([]string{"--no-fs"}, scopes...), ops)
			cmd.Env = append(cmd.Env, runEnv+"="+strconv.Itoa(abi))
			cmd.Stdout = &out // stderr, the report lines, is tested elsewhere
			if err := cmd.Run(); err != nil {
				t.Fatalf("ABI %d %v: %v", abi, scopes, err)
			}
			if want := strings.Join(results(ops, "ok", "ok"), "\n") + "\n"; out.String() != want {
				t.Errorf("ABI %d %v:\ngot:\n%swant:\n%s", abi, scopes, out.String(), want)
			}
		}
	}
}

// --no-fs without a scope has nothing to apply and is refused.
func TestNoFsAloneRefused(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	for _, args := range [][]string{{"--no-fs"}, {"--no-fs", "--unix", "/nope"}} {
		if code := runClaustrum(t, "real", append(args, "--", "/bin/touch", marker)...); code != exitUsage {
			t.Errorf("%v: exit=%d want %d", args, code, exitUsage)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("command ran despite refusal")
	}
}
