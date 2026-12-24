package main

import (
	"fmt"
	"io"
	"strings"

	ll "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

// scopeMode is the mode of --scope-signals, --scope-unix and --deny-tcp. It is independent of
// --best-effort, which governs only the path rules.
type scopeMode int

const (
	scopeOff scopeMode = iota
	scopeBestEffort
	scopeStrict
)

// scopeFlag is a flag.Value for --scope-signals and --scope-unix, each
// [=best-effort|strict]. It is a boolean-style flag, so the bare form means
// best-effort.
type scopeFlag scopeMode

func (f *scopeFlag) String() string {
	switch scopeMode(*f) {
	case scopeBestEffort:
		return "best-effort"
	case scopeStrict:
		return "strict"
	}
	return "off"
}

func (f *scopeFlag) Set(v string) error {
	switch v {
	case "true", "best-effort":
		// "true" is how the flag package reports the bare form; an explicit
		// =true is refused earlier by rejectScopeTrue.
		if scopeMode(*f) < scopeBestEffort {
			*f = scopeFlag(scopeBestEffort)
		}
	case "strict":
		// A repeated flag takes the strictest value.
		*f = scopeFlag(scopeStrict)
	default:
		return fmt.Errorf("invalid value %q (want best-effort or strict)", v)
	}
	return nil
}

func (f *scopeFlag) IsBoolFlag() bool { return true }

// scopeABI returns the Landlock ABI usable for the scopes, and whether the
// kernel is ABI 6 but lacks the signal-scoping bugfix (errata bit 0x2), in which
// case, like go-landlock, it reports ABI 5. It is a variable so tests can
// simulate an older kernel.
var scopeABI = func() (abi int, unfixed bool) {
	v := kernelABI()
	if v >= 6 {
		errata, err := ll.LandlockGetErrata()
		if err != nil || errata&0x2 == 0 {
			return 5, true
		}
	}
	return v, false
}

// rejectScopeTrue refuses an explicit --scope-signals=true or --scope-unix=true
// (or any other boolean spelling): the flag package cannot tell it from the bare form, and
// only best-effort and strict are valid values.
func rejectScopeTrue(argv []string) error {
	for _, a := range argv {
		if a == "--" {
			return nil
		}
		for _, name := range []string{"scope-signals", "scope-unix", "deny-tcp-mode"} {
			for _, p := range []string{"--" + name + "=", "-" + name + "="} {
				if v, ok := strings.CutPrefix(a, p); ok && v != "best-effort" && v != "strict" {
					return fmt.Errorf("invalid value %q for --%s (want best-effort or strict)", v, name)
				}
			}
		}
	}
	return nil
}

// planScope decides what to do about signal scoping given the usable ABI. It
// returns whether to apply the scope and, when non-zero, an exit code meaning
// claustrum must stop without running the command.
func planScope(mode scopeMode, abi int, unfixed bool, stderr io.Writer) (apply bool, exitCode int) {
	if mode == scopeOff {
		return false, 0
	}
	if abi >= 6 {
		return true, 0
	}
	return false, unavailable(mode, "signal scoping", abi, 6, unfixed, stderr)
}

// The ABI that first has each part of --scope-unix.
const (
	abstractUnixABI = 6 // scope for abstract sockets (Linux 6.12)
	pathUnixABI     = 9 // access right for path sockets (Linux 7.1)
)

// planUnix is planScope for --scope-unix. Its two parts are decided and reported
// separately, since a kernel can have the abstract one only. strict needs both.
func planUnix(mode scopeMode, abi int, unfixed bool, stderr io.Writer) (path, abstract bool, exitCode int) {
	if mode == scopeOff {
		return false, false, 0
	}
	path, abstract = abi >= pathUnixABI, abi >= abstractUnixABI
	if !path {
		exitCode = unavailable(mode, "unix path socket scoping", abi, pathUnixABI, unfixed, stderr)
	}
	if !abstract {
		exitCode = unavailable(mode, "abstract unix socket scoping", abi, abstractUnixABI, unfixed, stderr)
	}
	if exitCode != 0 {
		return false, false, exitCode
	}
	return path, abstract, 0
}

// unavailable reports a restriction the kernel cannot apply and returns the exit
// code to stop with (strict), or 0 to go on without it.
func unavailable(mode scopeMode, what string, abi, need int, unfixed bool, stderr io.Writer) int {
	why := fmt.Sprintf("Landlock ABI %d < %d", abi, need)
	if unfixed {
		why = "Landlock ABI 6 without the signal-scoping fix"
	}
	if mode == scopeStrict {
		fmt.Fprintf(stderr, "claustrum: %s unavailable (%s); refusing to run (strict)\n", what, why)
		return exitNoLandlock
	}
	fmt.Fprintf(stderr, "claustrum: %s unavailable (%s); continuing without it\n", what, why)
	return 0
}
