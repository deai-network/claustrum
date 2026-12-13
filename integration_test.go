package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
