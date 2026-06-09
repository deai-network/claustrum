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
