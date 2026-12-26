package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// buildBinary compiles claustrum once for the integration tests.
func buildBinary(t *testing.T) string {
	t.Helper()
	// CLAUSTRUM_TEST_BIN runs the tests against a prebuilt binary: needed where
	// the test runs outside the build host's own Landlock domain (a container),
	// since a nested domain inherits the outer one's restrictions.
	if b := os.Getenv("CLAUSTRUM_TEST_BIN"); b != "" {
		return b
	}
	bin := filepath.Join(t.TempDir(), "claustrum")
	out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput()
	if err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}
	return bin
}

func requireLandlock(t *testing.T) {
	t.Helper()
	if kernelABI() < 1 {
		t.Skip("Landlock unavailable on this kernel; skipping enforcement test")
	}
}

func TestEnforcementDeniesOutsideAllowlist(t *testing.T) {
	requireLandlock(t)
	bin := buildBinary(t)

	work := t.TempDir()
	allowed := filepath.Join(work, "allowed.txt")
	if err := os.WriteFile(allowed, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A secret OUTSIDE the allowlist.
	secretDir := t.TempDir()
	secret := filepath.Join(secretDir, "secret.txt")
	if err := os.WriteFile(secret, []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Allowlist: system dirs for /bin/cat to run, plus the work dir (ro).
	// Reading the allowed file must succeed; reading the secret must fail.
	mkArgs := func(target string) []string {
		return []string{
			"--rox", "/usr", "--rox", "/bin", "--rox", "/lib", "--rox", "/lib64",
			"--ro", work,
			"--best-effort",
			"--", "/bin/cat", target,
		}
	}

	// allowed read -> exit 0
	if out, err := exec.Command(bin, mkArgs(allowed)...).CombinedOutput(); err != nil {
		t.Fatalf("reading allowed file should succeed, got err=%v out=%s", err, out)
	}

	// denied read -> non-zero (cat cannot open it)
	if err := exec.Command(bin, mkArgs(secret)...).Run(); err == nil {
		t.Fatalf("reading secret outside allowlist should fail, but succeeded")
	}
}

func TestExecDeniedNamesThePath(t *testing.T) {
	requireLandlock(t)
	bin := buildBinary(t)

	// A runnable binary whose OWN directory is NOT granted: Landlock denies the
	// execve. claustrum must NAME the offending path (a bare "permission denied"
	// gives the operator no clue which path to grant).
	toolDir := t.TempDir()
	tool := filepath.Join(toolDir, "mytool")
	b, err := os.ReadFile("/bin/echo")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tool, b, 0o755); err != nil {
		t.Fatal(err)
	}

	// Grant the system dirs (loader + libs) but NOT toolDir.
	args := []string{
		"--rox", "/usr", "--rox", "/bin", "--rox", "/lib", "--rox", "/lib64",
		"--best-effort",
		"--", tool, "hi",
	}
	out, err := exec.Command(bin, args...).CombinedOutput()
	ee, ok := err.(*exec.ExitError)
	if !ok || ee.ExitCode() != exitExecFail {
		t.Fatalf("expected exec-fail exit %d, got %v (out=%s)", exitExecFail, err, out)
	}
	if !strings.Contains(string(out), tool) {
		t.Fatalf("error must name the offending path %q, got: %s", tool, out)
	}
}

func TestAbiMinFloorRefuses(t *testing.T) {
	bin := buildBinary(t)
	// Demand an absurd ABI floor; must refuse with exitNoLandlock and not run cat.
	cmd := exec.Command(bin, "--abi-min", "99", "--", "/bin/echo", "should-not-print")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected refusal, got success: %s", out)
	}
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != exitNoLandlock {
		t.Fatalf("expected exit %d, got %v (out=%s)", exitNoLandlock, err, out)
	}
}

// ---- device patterns, joined: a real opener, a real sandbox ----

// devicesLaunch is what every test of the device patterns starts from: the
// built claustrum and a short folder for the socket. It skips where the
// patterns cannot work.
func devicesLaunch(t *testing.T) (bin, dir string) {
	t.Helper()
	requireLandlock(t)
	needDevice(t, "/dev/full")
	bin, err := filepath.EvalSymlinks(buildBinary(t))
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(bin, "probe-devices").Output()
	if err != nil {
		t.Fatalf("probe-devices: %v", err)
	}
	if string(out) != "devices: on\n" {
		t.Skipf("%s", out)
	}
	return bin, socketDir(t)
}

// sandboxArgs grants what a shell and python need, and nothing below /dev.
func sandboxArgs(flags []string, cmd ...string) []string {
	args := []string{"--best-effort", "--rox", "/usr", "--rox", "/bin", "--rox", "/lib", "--rox", "/lib64",
		"--ro", "/etc", "--ro", "/proc"}
	args = append(args, flags...)
	return append(append(args, "--"), cmd...)
}

// run returns a command's output, its stderr and its exit code. It reads both
// to their end, so a process that kept one open would be seen to hold it up.
func runToEnd(t *testing.T, env []string, name string, args ...string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.WaitDelay = time.Second
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	if ctx.Err() != nil || (err != nil && !errors.As(err, &exit)) {
		t.Fatalf("%s %v: %v %v\n%s%s", name, args, err, ctx.Err(), &out, &errOut)
	}
	return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
}

const tryDevices = `
import errno, os
def show(f):
    try:
        print(f(), flush=True)
    except OSError as e:
        print(errno.errorcode[e.errno], flush=True)
def full():
    fd = os.open("/dev/full", os.O_RDWR)
    zero = os.read(fd, 1) == b"\0"
    try:
        os.write(fd, b"x")
    except OSError as e:
        return "%s %s" % (zero, errno.errorcode[e.errno])
show(full)
show(lambda: os.open("/dev/zero", os.O_RDONLY) and "opened")
show(lambda: "full" in os.listdir("/dev"))
show(lambda: open("/dev/urandom", "rb").read(1) and "read")
`

func TestDevicesInASandbox(t *testing.T) {
	bin, dir := devicesLaunch(t)
	py := python(t)
	for name, scopes := range map[string][]string{
		"paths only":  nil,
		"every scope": {"--scope-signals=strict", "--scope-unix=strict", "--deny-tcp", "1", "--deny-tcp-mode=strict"},
	} {
		t.Run(name, func(t *testing.T) {
			if abi, _ := scopeABI(); scopes != nil && abi < pathUnixABI {
				t.Skip("the kernel lacks a scope")
			}
			flags := append([]string{"--rw-dev", "/dev/ful*", "--dev-dir", dir}, scopes...)
			out, errOut, code := runToEnd(t, nil, bin, sandboxArgs(flags, bin, "with-devices", "--", py, "-B", "-c", tryDevices)...)
			if want := "True ENOSPC\nEACCES\nTrue\nEACCES\n"; out != want || errOut != "" || code != 0 {
				t.Errorf("under with-devices: exit %d, %q, stderr %q, want %q", code, out, errOut, want)
			}
			out, errOut, code = runToEnd(t, nil, bin, sandboxArgs(flags, py, "-B", "-c", tryDevices)...)
			if want := "EACCES\nEACCES\nTrue\nEACCES\n"; out != want || errOut != "" || code != 0 {
				t.Errorf("without it: exit %d, %q, stderr %q, want %q", code, out, errOut, want)
			}
		})
	}
}

const sayDeviceEnv = `printf '%s\n' "${CLAUSTRUM_DEVICES-unset}" "${CLAUSTRUM_SELF-unset}"`

// stale are the variables as a launch inside another launch would find them.
var stale = []string{"CLAUSTRUM_DEVICES=/old.sock#00", "CLAUSTRUM_SELF=/old"}

func TestDevicesEnvironment(t *testing.T) {
	bin, dir := devicesLaunch(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	out, errOut, code := runToEnd(t, stale, link,
		sandboxArgs([]string{"--ro-dev", "/dev/ful*", "--dev-dir", dir}, "/bin/sh", "-c", sayDeviceEnv)...)
	devices, self, _ := strings.Cut(strings.TrimSuffix(out, "\n"), "\n")
	want := "^" + regexp.QuoteMeta(dir) + `/dev-[0-9a-f]{16}\.sock#[0-9a-f]{32}$`
	if !regexp.MustCompile(want).MatchString(devices) || self != bin || errOut != "" || code != 0 {
		t.Errorf("with a pattern: exit %d, %q, stderr %q", code, out, errOut)
	}

	long := filepath.Join(t.TempDir(), strings.Repeat("x", 100))
	if err := os.Mkdir(long, 0o700); err != nil {
		t.Fatal(err)
	}
	out, errOut, code = runToEnd(t, stale, bin,
		sandboxArgs([]string{"--ro-dev", "/dev/ful*", "--dev-dir", long}, "/bin/sh", "-c", sayDeviceEnv+"; exit 7")...)
	note := regexp.MustCompile(`^claustrum: devices unavailable: the socket's path is longer than 107 bytes: [^\n]*; running without them\n$`)
	if out != "unset\nunset\n" || !note.MatchString(errOut) || code != 7 {
		t.Errorf("no opener: exit %d, %q, stderr %q", code, out, errOut)
	}

	for name, flags := range map[string][]string{
		"no pattern":           sandboxArgs(nil, "/bin/sh", "-c", sayDeviceEnv),
		"a folder, no pattern": sandboxArgs([]string{"--dev-dir", dir}, "/bin/sh", "-c", sayDeviceEnv),
		"no path rules":        {"--no-fs", "--scope-signals", "--", "/bin/sh", "-c", sayDeviceEnv},
	} {
		out, errOut, code = runToEnd(t, stale, bin, flags...)
		if out != "unset\nunset\n" || code != 0 || strings.Contains(errOut, "device") {
			t.Errorf("%s: exit %d, %q, stderr %q", name, code, out, errOut)
		}
	}
}

// A caller that reads the output to its end does not wait for the opener or for
// what with-devices started beside the command.
func TestDevicesOutputEndsAtOnce(t *testing.T) {
	bin, dir := devicesLaunch(t)
	flags := []string{"--rw-dev", "/dev/ful*", "--dev-dir", dir, "--rw", "/dev/null"}
	for _, cmd := range [][]string{{"/bin/echo", "hi"}, {bin, "with-devices", "--", "/bin/echo", "hi"}} {
		start := time.Now()
		out, errOut, code := runToEnd(t, nil, bin, sandboxArgs(flags, cmd...)...)
		if out != "hi\n" || errOut != "" || code != 0 || time.Since(start) > 5*time.Second {
			t.Errorf("%v: exit %d, %q, stderr %q after %v", cmd, code, out, errOut, time.Since(start))
		}
	}
}
