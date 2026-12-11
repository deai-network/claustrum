package main

import (
	"bytes"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestScopeFlagParsing(t *testing.T) {
	cases := []struct {
		args []string
		want scopeMode
		bad  bool
	}{
		{args: nil, want: scopeOff},
		{args: []string{"--scope-signals"}, want: scopeBestEffort},
		{args: []string{"--scope-signals=best-effort"}, want: scopeBestEffort},
		{args: []string{"--scope-signals=strict"}, want: scopeStrict},
		{args: []string{"--scope-signals=bogus"}, bad: true},
	}
	for _, c := range cases {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(&bytes.Buffer{})
		var m scopeMode
		fs.Var((*scopeFlag)(&m), "scope-signals", "")
		err := fs.Parse(append(c.args, "--", "x"))
		if c.bad {
			if err == nil {
				t.Errorf("%v: expected error", c.args)
			}
			continue
		}
		if err != nil || m != c.want || fs.NArg() != 1 {
			t.Errorf("%v: got mode=%v err=%v nargs=%d, want %v", c.args, m, err, fs.NArg(), c.want)
		}
	}
}

func TestPlanScope(t *testing.T) {
	const msg = "claustrum: signal scoping unavailable (Landlock ABI 5 < 6); continuing without it\n"
	var buf bytes.Buffer

	if apply, code := planScope(scopeOff, 5, &buf); apply || code != 0 || buf.Len() != 0 {
		t.Errorf("off: apply=%v code=%d out=%q", apply, code, buf.String())
	}
	if apply, code := planScope(scopeBestEffort, 6, &buf); !apply || code != 0 || buf.Len() != 0 {
		t.Errorf("best-effort ABI6: apply=%v code=%d out=%q", apply, code, buf.String())
	}
	if apply, code := planScope(scopeBestEffort, 5, &buf); apply || code != 0 || buf.String() != msg {
		t.Errorf("best-effort ABI5: apply=%v code=%d out=%q", apply, code, buf.String())
	}
	buf.Reset()
	if apply, code := planScope(scopeStrict, 6, &buf); !apply || code != 0 {
		t.Errorf("strict ABI6: apply=%v code=%d", apply, code)
	}
	if apply, code := planScope(scopeStrict, 0, &buf); apply || code != exitNoLandlock {
		t.Errorf("strict ABI0: apply=%v code=%d", apply, code)
	}
	if !strings.Contains(buf.String(), "signal scoping unavailable (Landlock ABI 0 < 6)") {
		t.Errorf("strict message missing: %q", buf.String())
	}
}

// With the ABI seam faked below 6, strict must exit 3 before running anything.
func TestRunStrictOnOldABIRefuses(t *testing.T) {
	old := scopeABI
	scopeABI = func() int { return 5 }
	defer func() { scopeABI = old }()
	marker := filepath.Join(t.TempDir(), "ran")
	code := run([]string{"--no-fs", "--scope-signals=strict", "--", "/bin/touch", marker})
	if code != exitNoLandlock {
		t.Fatalf("exit=%d want %d", code, exitNoLandlock)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("command ran despite strict refusal")
	}
}

func TestNoFsRequiresScopeAndNoGrants(t *testing.T) {
	if code := run([]string{"--no-fs", "--", "/bin/true"}); code != exitUsage {
		t.Errorf("--no-fs alone: exit=%d want %d", code, exitUsage)
	}
	if code := run([]string{"--no-fs", "--scope-signals", "--ro", "/tmp", "--", "/bin/true"}); code != exitUsage {
		t.Errorf("--no-fs with grants: exit=%d want %d", code, exitUsage)
	}
}

func requireScoping(t *testing.T) {
	t.Helper()
	if scopeABI() < 6 {
		t.Skip("Landlock signal scoping (ABI 6 with errata fix) unavailable; skipping")
	}
}

func TestScopedChildCannotSignalOutside(t *testing.T) {
	requireScoping(t)
	bin := buildBinary(t)

	outside := exec.Command("sleep", "60")
	if err := outside.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { outside.Process.Kill(); outside.Wait() }()

	script := `kill -0 "$1"`
	out, err := exec.Command(bin, "--no-fs", "--scope-signals=strict", "--",
		"sh", "-c", script, "sh", strconv.Itoa(outside.Process.Pid)).CombinedOutput()
	if err == nil {
		t.Fatalf("scoped kill -0 on outside process should fail; out=%s", out)
	}
	if !strings.Contains(string(out), "not permitted") {
		t.Fatalf("expected EPERM text, got: %s", out)
	}
	// Control: unscoped, the same signal works.
	if out, err := exec.Command("sh", "-c", script, "sh", strconv.Itoa(outside.Process.Pid)).CombinedOutput(); err != nil {
		t.Fatalf("control kill -0 failed: %v %s", err, out)
	}
	if err := outside.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("outside process should be alive: %v", err)
	}
}

func TestScopedChildCanSignalOwnChild(t *testing.T) {
	requireScoping(t)
	bin := buildBinary(t)
	out, err := exec.Command(bin, "--no-fs", "--scope-signals", "--",
		"sh", "-c", `sleep 30 & kill -0 $! && kill $!`).CombinedOutput()
	if err != nil {
		t.Fatalf("scoped child should signal its own child: %v %s", err, out)
	}
}

func TestNoFsLeavesFilesystemUntouched(t *testing.T) {
	requireScoping(t)
	bin := buildBinary(t)
	dir := t.TempDir()
	f := filepath.Join(dir, "f.txt")
	out, err := exec.Command(bin, "--no-fs", "--scope-signals", "--",
		"sh", "-c", `echo hi > "$1" && cat "$1" && rm "$1"`, "sh", f).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "hi" {
		t.Fatalf("filesystem should be unrestricted: err=%v out=%s", err, out)
	}
}

// On a kernel below ABI 6 the real binary must warn and still run (best-effort).
func TestBestEffortOnOldKernelRuns(t *testing.T) {
	if scopeABI() >= 6 {
		t.Skip("kernel has signal scoping; the old-ABI path is covered by TestPlanScope")
	}
	bin := buildBinary(t)
	out, err := exec.Command(bin, "--no-fs", "--scope-signals", "--", "echo", "ran").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "ran") || !strings.Contains(string(out), "signal scoping unavailable") {
		t.Fatalf("err=%v out=%s", err, out)
	}
}
