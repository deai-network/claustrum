# Claustrum Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build `claustrum`, a static Go CLI that confines a command to a filesystem allowlist using Linux Landlock, then `exec`s it.

**Architecture:** A single `package main` at the repo root. Pure logic (access-set construction, rule building, exit-code mapping) is unit-tested; the actual Landlock enforcement is verified by an integration test that builds the binary and runs it on a Landlock-capable kernel. The tool resolves the command path, checks the kernel's Landlock ABI, applies one `RestrictPaths` ruleset (filesystem rights only — network is left unrestricted by design), then `syscall.Exec`s the command so it inherits the restriction.

**Tech Stack:** Go (module `github.com/deai-network/claustrum`), `github.com/landlock-lsm/go-landlock` v0.6.0, stdlib `flag` (no extra CLI dependency), GNU Make.

---

## Background the engineer needs

**Landlock model.** Landlock is a Linux LSM (5.13+) that lets an unprivileged
process restrict its own filesystem access via an allowlist of path hierarchies,
enforced by the kernel and inherited across `execve`. `go-landlock` wraps it.

**Key `go-landlock` API (verified against v0.6.0):**

- Access-right bit constants live in `github.com/landlock-lsm/go-landlock/landlock/syscall`
  (import alias `ll`): `AccessFSExecute`, `AccessFSReadFile`, `AccessFSReadDir`,
  `AccessFSWriteFile`, `AccessFSRemoveDir`, `AccessFSRemoveFile`, `AccessFSMakeChar`,
  `AccessFSMakeDir`, `AccessFSMakeReg`, `AccessFSMakeSock`, `AccessFSMakeFifo`,
  `AccessFSMakeBlock`, `AccessFSMakeSym`, `AccessFSRefer`, `AccessFSTruncate`,
  `AccessFSIoctlDev`.
- `ll.LandlockGetABIVersion() (int, error)` returns the kernel's supported Landlock
  ABI version (`0` = Landlock present but no ABI / disabled; a negative/error
  result means the syscall is unavailable, i.e. no Landlock).
- `landlock.AccessFSSet` is a `uint64` bitmask. Build one by OR-ing the `ll.*`
  constants and converting: `landlock.AccessFSSet(ll.AccessFSReadFile | ...)`.
- `landlock.NewConfig(args ...any) (*Config, error)` — passing a single
  `landlock.AccessFSSet` makes a Config that **handles only those filesystem
  rights and no network rights** (so network is NOT restricted). This is exactly
  what we want; do NOT use `landlock.V4/V5/V6`, which also handle network and
  would deny all TCP.
- `cfg.BestEffort() Config` returns a Config that degrades gracefully on older
  kernels (masks unsupported rights) instead of failing.
- `landlock.PathAccess(set landlock.AccessFSSet, paths ...string) FSRule` builds a
  rule; `.IgnoreIfMissing()` makes a non-existent path a no-op.
- `cfg.RestrictPaths(rules ...landlock.Rule) error` applies the ruleset. It sets
  `PR_SET_NO_NEW_PRIVS` internally — do not set it yourself.

**Exec.** After restricting, replace the process image with
`syscall.Exec(path, argv, env)` so the command (and its children) run confined.
Resolve the command path with `exec.LookPath` BEFORE restricting.

**We deliberately do NOT handle `AccessFSIoctlDev`** — leaving device `ioctl`
unrestricted so terminals/devices in allowed paths keep working.

## File structure

- `go.mod`, `go.sum` — module definition + locked deps.
- `Makefile` — canonical entry point (`help` default, `build`, `test`, `release`).
- `.gitignore` — ignore build output.
- `exit.go` — exit-code constants.
- `access.go` — per-mode access-set definitions (pure).
- `rules.go` — build `[]landlock.Rule` from grant lists (pure).
- `sandbox.go` — ABI check + apply restriction.
- `run.go` — resolve command path + exec.
- `main.go` — flag parsing, orchestration, exit-code wiring.
- `access_test.go`, `rules_test.go` — unit tests (no kernel needed).
- `integration_test.go` — builds the binary, asserts enforcement (kernel needed).
- `README.md` — usage.

---

## Task 1: Scaffold module, Makefile, gitignore

**Files:**
- Create: `go.mod`
- Create: `.gitignore`
- Create: `Makefile`

- [ ] **Step 1: Create `go.mod`**

```
module github.com/deai-network/claustrum

go 1.24.0

require github.com/landlock-lsm/go-landlock v0.6.0
```

(`go 1.24.0` is required: go-landlock v0.6.0 declares `go 1.24.0` in its own
`go.mod`, so a lower directive fails to build. `go mod tidy` in Task 9 adds the
indirect requires `golang.org/x/sys` and `kernel.org/pub/linux/libs/security/libcap/psx`.)

- [ ] **Step 2: Create `.gitignore`**

```
/dist/
/claustrum
*.out
```

- [ ] **Step 3: Create `Makefile`**

```makefile
# Claustrum — filesystem-allowlist sandbox launcher.
BINARY      := claustrum
PKG         := github.com/deai-network/claustrum
DIST        := dist
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
GOFLAGS     := -trimpath
LDFLAGS     := -s -w -X main.version=$(VERSION)
PLATFORMS   := linux/amd64 linux/arm64

.DEFAULT_GOAL := help

## help: list targets and tunable variables
help:
	@echo "claustrum — make targets:"
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/## //'
	@echo ""
	@echo "Variables:"
	@echo "  VERSION   release/build version (default: git describe; current: $(VERSION))"
	@echo "  GOARCH    target arch for 'build' (e.g. arm64)"
	@echo "  DIST      output dir for release artifacts (default: $(DIST))"

## build: build a static binary for the host (or GOARCH) into ./$(BINARY)
build:
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o $(BINARY) .

## test: run the full test suite
test:
	go test ./...

## fmt: format the code
fmt:
	go fmt ./...

## vet: run go vet
vet:
	go vet ./...

## clean: remove build artifacts
clean:
	rm -rf $(BINARY) $(DIST)

## release: build static binaries for all platforms, checksum, tag, and publish a GitHub release (requires VERSION=vX.Y.Z and gh)
release:
	@test "$(VERSION)" != "dev" || { echo "set VERSION=vX.Y.Z"; exit 2; }
	rm -rf $(DIST) && mkdir -p $(DIST)
	@for p in $(PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; \
	  out=$(DIST)/$(BINARY)-$$os-$$arch; \
	  echo "building $$out"; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o $$out . || exit 1; \
	done
	cd $(DIST) && sha256sum * > SHA256SUMS
	git tag -a $(VERSION) -m "claustrum $(VERSION)"
	git push origin $(VERSION)
	gh release create $(VERSION) $(DIST)/* --title "claustrum $(VERSION)" --notes "claustrum $(VERSION)"

.PHONY: help build test fmt vet clean release
```

- [ ] **Step 4: Verify `make help` works and lists targets**

Run: `cd ~/deai/claustrum && make help`
Expected: prints the target list including `build`, `test`, `release`, and the Variables block.

- [ ] **Step 5: Commit**

```bash
git add go.mod .gitignore Makefile
git commit -m "build: go module scaffold and Makefile (help/build/test/release)"
```

---

## Task 2: Exit codes

**Files:**
- Create: `exit.go`

- [ ] **Step 1: Create `exit.go`**

```go
package main

// Exit codes. On the success path the process is replaced via exec and the
// command's own status propagates; these codes apply only when claustrum itself
// decides not to (or cannot) run the command.
const (
	exitUsage      = 2   // bad flags or arguments; command NOT run
	exitNoLandlock = 3   // Landlock unavailable or below --abi-min; command NOT run
	exitExecFail   = 126 // command found but could not be executed
	exitNotFound   = 127 // command not found on PATH
)
```

- [ ] **Step 2: Verify it compiles**

Run: `cd ~/deai/claustrum && go vet ./...`
Expected: passes (no output / exit 0). Use `go vet`, not `go build`: the sources
compile cleanly, but `go build` would fail at the **link** step with "function
main is undeclared in the main package" because `func main` does not exist until
Task 7. That link error is expected at this point and is not a defect.

- [ ] **Step 3: Commit**

```bash
git add exit.go
git commit -m "feat: exit-code constants"
```

---

## Task 3: Access sets (TDD)

**Files:**
- Create: `access.go`
- Test: `access_test.go`

- [ ] **Step 1: Write the failing test**

```go
package main

import (
	"testing"

	"github.com/landlock-lsm/go-landlock/landlock"
	ll "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

func TestAccessSets(t *testing.T) {
	exec := landlock.AccessFSSet(ll.AccessFSExecute)
	write := landlock.AccessFSSet(ll.AccessFSWriteFile)

	// roSet: readable, NOT executable, NOT writable
	if roSet&exec != 0 {
		t.Errorf("roSet must not grant execute")
	}
	if roSet&write != 0 {
		t.Errorf("roSet must not grant write")
	}
	// roxSet: read + execute, NOT writable
	if roxSet&exec == 0 {
		t.Errorf("roxSet must grant execute")
	}
	if roxSet&write != 0 {
		t.Errorf("roxSet must not grant write")
	}
	// rwSet: read + write, NOT executable
	if rwSet&write == 0 {
		t.Errorf("rwSet must grant write")
	}
	if rwSet&exec != 0 {
		t.Errorf("rwSet must not grant execute")
	}
	// rwxSet: read + write + execute
	if rwxSet&exec == 0 || rwxSet&write == 0 {
		t.Errorf("rwxSet must grant write and execute")
	}
	// handledFS is the union and must not include ioctl-dev
	if handledFS&landlock.AccessFSSet(ll.AccessFSIoctlDev) != 0 {
		t.Errorf("handledFS must not handle ioctl-dev (leave device ioctl unrestricted)")
	}
	if handledFS != roSet|roxSet|rwSet|rwxSet {
		t.Errorf("handledFS must equal the union of all mode sets")
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./... -run TestAccessSets -v`
Expected: FAIL — `undefined: roSet` (and friends).

- [ ] **Step 3: Create `access.go`**

```go
package main

import (
	"github.com/landlock-lsm/go-landlock/landlock"
	ll "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

// Component rights. Refer (cross-directory rename/link) and Truncate are
// included with write so renames and truncations work inside writable trees;
// on kernels too old to support them, --best-effort masks them off.
const (
	readRights = landlock.AccessFSSet(ll.AccessFSReadFile | ll.AccessFSReadDir)
	execRight  = landlock.AccessFSSet(ll.AccessFSExecute)
	writeRights = landlock.AccessFSSet(
		ll.AccessFSWriteFile | ll.AccessFSRemoveDir | ll.AccessFSRemoveFile |
			ll.AccessFSMakeChar | ll.AccessFSMakeDir | ll.AccessFSMakeReg |
			ll.AccessFSMakeSock | ll.AccessFSMakeFifo | ll.AccessFSMakeBlock |
			ll.AccessFSMakeSym | ll.AccessFSRefer | ll.AccessFSTruncate)
)

// Per-mode access sets, one per CLI grant flag.
const (
	roSet  = readRights                          // --ro
	roxSet = readRights | execRight              // --rox
	rwSet  = readRights | writeRights            // --rw
	rwxSet = readRights | writeRights | execRight // --rwx
)

// handledFS is the full set of rights the ruleset governs. Deliberately excludes
// AccessFSIoctlDev so device ioctls remain unrestricted.
const handledFS = roSet | roxSet | rwSet | rwxSet
```

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./... -run TestAccessSets -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add access.go access_test.go
git commit -m "feat: per-mode Landlock access sets"
```

---

## Task 4: Rule building (TDD)

**Files:**
- Create: `rules.go`
- Test: `rules_test.go`

- [ ] **Step 1: Write the failing test**

```go
package main

import "testing"

func TestBuildRulesCount(t *testing.T) {
	g := grants{
		ro:  []string{"/etc"},
		rox: []string{"/usr", "/bin"},
		rw:  []string{"/tmp/work"},
		rwx: nil,
	}
	rules := buildRules(g)
	if len(rules) != 4 {
		t.Fatalf("expected 4 rules, got %d", len(rules))
	}
}

func TestBuildRulesEmpty(t *testing.T) {
	if len(buildRules(grants{})) != 0 {
		t.Fatalf("expected no rules for empty grants")
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./... -run TestBuildRules -v`
Expected: FAIL — `undefined: grants` / `undefined: buildRules`.

- [ ] **Step 3: Create `rules.go`**

```go
package main

import "github.com/landlock-lsm/go-landlock/landlock"

// grants holds the path lists for each access mode, as parsed from the CLI.
type grants struct {
	ro  []string
	rox []string
	rw  []string
	rwx []string
}

// buildRules converts grants into Landlock rules. Missing paths are ignored so
// allowlisting an optional path never hard-fails.
func buildRules(g grants) []landlock.Rule {
	var rules []landlock.Rule
	add := func(set landlock.AccessFSSet, paths []string) {
		for _, p := range paths {
			rules = append(rules, landlock.PathAccess(set, p).IgnoreIfMissing())
		}
	}
	add(roSet, g.ro)
	add(roxSet, g.rox)
	add(rwSet, g.rw)
	add(rwxSet, g.rwx)
	return rules
}
```

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./... -run TestBuildRules -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add rules.go rules_test.go
git commit -m "feat: build Landlock rules from grants"
```

---

## Task 5: ABI check (TDD for the pure comparison)

**Files:**
- Create: `sandbox.go`
- Test: add to `rules_test.go` (or a new `sandbox_test.go`)

- [ ] **Step 1: Write the failing test**

Create `sandbox_test.go`:

```go
package main

import "testing"

func TestABIMeetsFloor(t *testing.T) {
	cases := []struct {
		have, min int
		ok        bool
	}{
		{have: 0, min: 1, ok: false},  // landlock absent/disabled
		{have: 1, min: 1, ok: true},
		{have: 5, min: 1, ok: true},
		{have: 2, min: 3, ok: false},
	}
	for _, c := range cases {
		if got := abiMeetsFloor(c.have, c.min); got != c.ok {
			t.Errorf("abiMeetsFloor(%d,%d)=%v want %v", c.have, c.min, got, c.ok)
		}
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./... -run TestABIMeetsFloor -v`
Expected: FAIL — `undefined: abiMeetsFloor`.

- [ ] **Step 3: Create `sandbox.go`**

```go
package main

import (
	"github.com/landlock-lsm/go-landlock/landlock"
	ll "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

// abiMeetsFloor reports whether a kernel Landlock ABI of `have` satisfies a
// required minimum of `min`. An ABI of 0 (or below) never satisfies any floor.
func abiMeetsFloor(have, min int) bool {
	return have >= 1 && have >= min
}

// kernelABI returns the running kernel's supported Landlock ABI version, or 0 if
// Landlock is unavailable.
func kernelABI() int {
	v, err := ll.LandlockGetABIVersion()
	if err != nil || v < 0 {
		return 0
	}
	return v
}

// applySandbox restricts the current process to the given rules. With bestEffort,
// rights unsupported by the kernel are masked off instead of failing.
func applySandbox(rules []landlock.Rule, bestEffort bool) error {
	cfg, err := landlock.NewConfig(handledFS)
	if err != nil {
		return err
	}
	c := *cfg
	if bestEffort {
		c = c.BestEffort()
	}
	return c.RestrictPaths(rules...)
}
```

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./... -run TestABIMeetsFloor -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add sandbox.go sandbox_test.go
git commit -m "feat: Landlock ABI check and sandbox application"
```

---

## Task 6: Resolve + exec

**Files:**
- Create: `run.go`

- [ ] **Step 1: Create `run.go`**

```go
package main

import (
	"os"
	"os/exec"
	"syscall"
)

// execCommand resolves args[0] on PATH and replaces the current process with it,
// passing the environment through unchanged. It only returns on failure, with an
// appropriate exit code. Callers must apply the sandbox BEFORE calling this so
// the command inherits the restriction.
func execCommand(args []string) (int, error) {
	path, err := exec.LookPath(args[0])
	if err != nil {
		return exitNotFound, err
	}
	// syscall.Exec replaces the process image; it returns only on error.
	err = syscall.Exec(path, args, os.Environ())
	return exitExecFail, err
}
```

- [ ] **Step 2: Verify it compiles**

Run: `go build ./...`
Expected: builds clean.

- [ ] **Step 3: Commit**

```bash
git add run.go
git commit -m "feat: resolve command path and exec"
```

---

## Task 7: main — flag parsing and orchestration

**Files:**
- Create: `main.go`

- [ ] **Step 1: Create `main.go`**

```go
package main

import (
	"flag"
	"fmt"
	"os"
)

// version is set via -ldflags at build time.
var version = "dev"

// stringSlice is a repeatable string flag (e.g. --ro A --ro B).
type stringSlice []string

func (s *stringSlice) String() string { return fmt.Sprintf("%v", []string(*s)) }
func (s *stringSlice) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func usage(w *os.File) {
	fmt.Fprintf(w, `claustrum %s — run a command confined to a filesystem allowlist (Landlock).

Usage:
  claustrum [--ro P]... [--rox P]... [--rw P]... [--rwx P]... \
            [--best-effort] [--abi-min N] -- CMD [ARGS...]

Grants (repeatable):
  --ro   PATH   read-only
  --rox  PATH   read + execute (system binaries/libraries)
  --rw   PATH   read + write
  --rwx  PATH   read + write + execute

Options:
  --best-effort   degrade on older kernels instead of failing
  --abi-min N     require Landlock ABI >= N, else exit %d without running CMD
  --version       print version and exit

Anything not granted is denied (EACCES). Network is not restricted.
`, version, exitNoLandlock)
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(argv []string) int {
	fs := flag.NewFlagSet("claustrum", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var g grants
	var bestEffort, showVersion bool
	var abiMin int
	fs.Var((*stringSlice)(&g.ro), "ro", "read-only path (repeatable)")
	fs.Var((*stringSlice)(&g.rox), "rox", "read+exec path (repeatable)")
	fs.Var((*stringSlice)(&g.rw), "rw", "read+write path (repeatable)")
	fs.Var((*stringSlice)(&g.rwx), "rwx", "read+write+exec path (repeatable)")
	fs.BoolVar(&bestEffort, "best-effort", false, "degrade on older kernels")
	fs.IntVar(&abiMin, "abi-min", 0, "minimum required Landlock ABI")
	fs.BoolVar(&showVersion, "version", false, "print version and exit")
	fs.Usage = func() { usage(os.Stderr) }

	if err := fs.Parse(argv); err != nil {
		return exitUsage
	}
	if showVersion {
		fmt.Println(version)
		return 0
	}
	cmd := fs.Args()
	if len(cmd) == 0 {
		usage(os.Stderr)
		return exitUsage
	}

	// Enforce the ABI floor / availability before doing anything else.
	have := kernelABI()
	if abiMin > 0 && !abiMeetsFloor(have, abiMin) {
		fmt.Fprintf(os.Stderr, "claustrum: Landlock ABI %d < required %d; refusing to run unsandboxed\n", have, abiMin)
		return exitNoLandlock
	}
	if have < 1 {
		fmt.Fprintln(os.Stderr, "claustrum: Landlock unavailable; refusing to run unsandboxed")
		return exitNoLandlock
	}

	if err := applySandbox(buildRules(g), bestEffort); err != nil {
		fmt.Fprintf(os.Stderr, "claustrum: applying sandbox: %v\n", err)
		return exitNoLandlock
	}

	code, err := execCommand(cmd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "claustrum: %v\n", err)
	}
	return code
}
```

- [ ] **Step 2: Build the binary**

Run: `make build`
Expected: produces `./claustrum`.

- [ ] **Step 3: Smoke-test version + usage**

Run: `./claustrum --version`
Expected: prints a version string (e.g. `dev`).

Run: `./claustrum`
Expected: prints usage to stderr, exit code 2 (`echo $?` → 2).

- [ ] **Step 4: Commit**

```bash
git add main.go
git commit -m "feat: CLI flag parsing and orchestration"
```

---

## Task 8: Integration test — real enforcement

**Files:**
- Create: `integration_test.go`

- [ ] **Step 1: Write the test**

```go
package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// buildBinary compiles claustrum once for the integration tests.
func buildBinary(t *testing.T) string {
	t.Helper()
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
```

- [ ] **Step 2: Run the integration tests**

Run: `go test ./... -run 'TestEnforcement|TestAbiMin' -v`
Expected: PASS (the enforcement test skips only if the kernel lacks Landlock; on this engine it runs).

- [ ] **Step 3: Run the full suite**

Run: `make test`
Expected: all tests PASS.

- [ ] **Step 4: Commit**

```bash
git add integration_test.go
git commit -m "test: integration tests for enforcement and abi-min floor"
```

---

## Task 9: README and module tidy

**Files:**
- Create: `README.md`
- Modify: `go.mod`, `go.sum` (via `go mod tidy`)

- [ ] **Step 1: Create `README.md`**

```markdown
# claustrum

Run a command confined to a filesystem allowlist, using the Linux Landlock LSM.
Unprivileged — no root, no containers, no namespaces.

## Usage

    claustrum [--ro P]... [--rox P]... [--rw P]... [--rwx P]... \
              [--best-effort] [--abi-min N] -- CMD [ARGS...]

| Flag | Grants |
|------|--------|
| `--ro`  | read-only |
| `--rox` | read + execute |
| `--rw`  | read + write |
| `--rwx` | read + write + execute |

`--best-effort` degrades on older kernels instead of failing. `--abi-min N`
refuses to run unless the kernel's Landlock ABI is at least `N`. Anything not
granted is denied (`EACCES`). Network is not restricted.

## Build

    make build      # static binary for the host
    make test
    make help       # all targets

Requires Linux 5.13+ with Landlock enabled.

## License

Apache-2.0.
```

- [ ] **Step 2: Tidy modules**

Run: `go mod tidy`
Expected: `go.sum` populated with `go-landlock` and `golang.org/x/sys`.

- [ ] **Step 3: Verify build + tests still pass**

Run: `make build && make test`
Expected: binary builds, all tests PASS.

- [ ] **Step 4: Commit**

```bash
git add README.md go.mod go.sum
git commit -m "docs: README; tidy modules"
```

---

## Task 10: Publish repository and cut the first release

**Files:** none (repo operations).

- [ ] **Step 1: Create the GitHub repo and push**

```bash
cd ~/deai/claustrum
gh repo create deai-network/claustrum --public --source=. --remote=origin --push
```
Expected: repo created, `main` pushed.

- [ ] **Step 2: Sanity-check the tree is clean and tests pass**

Run: `git status --porcelain && make test`
Expected: no uncommitted changes; tests PASS.

- [ ] **Step 3: Cut the first release**

```bash
make release VERSION=v0.1.0
```
Expected: builds `dist/claustrum-linux-amd64`, `dist/claustrum-linux-arm64`, `dist/SHA256SUMS`; tags `v0.1.0`, pushes the tag, and creates the GitHub release with artifacts.

- [ ] **Step 4: Verify the release**

Run: `gh release view v0.1.0`
Expected: shows the release with the two binaries and `SHA256SUMS` attached.

---

## Self-review notes

- **Spec coverage:** CLI contract (Task 7), four grant modes + access semantics
  (Tasks 3–4), `--best-effort`/`--abi-min`/exit codes (Tasks 5,7), single
  `RestrictPaths` / FS-only / no-net (Task 5), ignore-if-missing (Task 4),
  no `ioctl-dev` handling (Task 3), static build + cross-compile + Makefile
  (Tasks 1,10), tests (Tasks 3–5,8), distribution/release (Tasks 1,10),
  README/license (Task 9, existing `LICENSE`). All covered.
- **No placeholders:** every code/command step is concrete.
- **Type consistency:** `grants`, `buildRules`, `roSet/roxSet/rwSet/rwxSet`,
  `handledFS`, `abiMeetsFloor`, `kernelABI`, `applySandbox`, `execCommand`,
  `run`, exit-code constants are defined once and used consistently.
