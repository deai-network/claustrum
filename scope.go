package main

import (
	"fmt"
	"io"

	"github.com/landlock-lsm/go-landlock/landlock"
	ll "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

// scopeMode is the mode of --scope-signals. It is independent of --best-effort,
// which governs only the path rules.
type scopeMode int

const (
	scopeOff scopeMode = iota
	scopeBestEffort
	scopeStrict
)

// scopeFlag is a flag.Value for --scope-signals[=best-effort|strict]. It is a
// boolean-style flag, so the bare form means best-effort.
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
		*f = scopeFlag(scopeBestEffort)
	case "strict":
		*f = scopeFlag(scopeStrict)
	default:
		return fmt.Errorf("invalid value %q (want best-effort or strict)", v)
	}
	return nil
}

func (f *scopeFlag) IsBoolFlag() bool { return true }

// scopeABI returns the Landlock ABI usable for signal scoping. It is a variable
// so tests can simulate an older kernel. Like go-landlock, it treats ABI 6 as
// ABI 5 when the kernel lacks the signal-scoping bugfix (errata bit 0x2).
var scopeABI = func() int {
	v := kernelABI()
	if v >= 6 {
		errata, err := ll.LandlockGetErrata()
		if err != nil || errata&0x2 == 0 {
			return 5
		}
	}
	return v
}

// planScope decides what to do about signal scoping given the usable ABI. It
// returns whether to apply the scope and, when non-zero, an exit code meaning
// claustrum must stop without running the command.
func planScope(mode scopeMode, abi int, stderr io.Writer) (apply bool, exitCode int) {
	if mode == scopeOff {
		return false, 0
	}
	if abi >= 6 {
		return true, 0
	}
	if mode == scopeStrict {
		fmt.Fprintf(stderr, "claustrum: signal scoping unavailable (Landlock ABI %d < 6); refusing to run (strict)\n", abi)
		return false, exitNoLandlock
	}
	fmt.Fprintf(stderr, "claustrum: signal scoping unavailable (Landlock ABI %d < 6); continuing without it\n", abi)
	return false, 0
}

// applyScope restricts signals to the current Landlock domain.
func applyScope() error {
	cfg, err := landlock.NewConfig(landlock.ScopedSet(ll.ScopeSignal))
	if err != nil {
		return err
	}
	return cfg.RestrictScoped()
}
