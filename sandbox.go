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
// rights unsupported by the kernel are masked off instead of failing. With
// scopeSignals, the signal scope goes into the same ruleset as the path rules:
// one Landlock layer. A second layer handling no filesystem rights would make
// the kernel refuse every rename and hard link between two directories (EXDEV),
// since such a layer does not handle the "refer" right (claustrum v0.2.0's bug).
// The caller decides beforehand (planScope) that the kernel supports the scope.
func applySandbox(rules []landlock.Rule, bestEffort, scopeSignals bool) error {
	args := []any{handledFS}
	if scopeSignals {
		args = append(args, landlock.ScopedSet(ll.ScopeSignal))
	}
	cfg, err := landlock.NewConfig(args...)
	if err != nil {
		return err
	}
	c := *cfg
	if bestEffort {
		c = c.BestEffort()
	}
	if scopeSignals {
		return c.Restrict(rules...)
	}
	return c.RestrictPaths(rules...)
}
