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
