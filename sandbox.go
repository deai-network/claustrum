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

// restrictions are what applies besides the path grants.
type restrictions struct {
	signals      bool // signal scope
	abstractUnix bool // abstract unix socket scope
	pathUnix     bool // path socket access right
}

func (r restrictions) scoped() landlock.ScopedSet {
	var s landlock.ScopedSet
	if r.signals {
		s |= ll.ScopeSignal
	}
	if r.abstractUnix {
		s |= ll.ScopeAbstractUnixSocket
	}
	return s
}

// applySandbox restricts the current process to the given rules. With bestEffort,
// rights unsupported by the kernel are masked off instead of failing. The scopes
// go into the same ruleset as the path rules: one Landlock layer. A second layer
// handling no filesystem rights would make the kernel refuse every rename and
// hard link between two directories (EXDEV), since such a layer does not handle
// the "refer" right (claustrum v0.2.0's bug).
// The caller decides beforehand (planScope, planUnix) that the kernel supports
// what r asks for.
func applySandbox(rules []landlock.Rule, bestEffort bool, r restrictions) error {
	handled := handledFS
	if r.pathUnix {
		handled |= unixSet
	}
	return restrict(handled, rules, bestEffort, r.scoped())
}

// applyNoFS applies r without path grants. A layer of scopes alone makes the
// kernel refuse renames and links between directories, so with --scope-unix the
// layer also handles "refer" and grants it everywhere. The path socket right,
// itself a filesystem right, goes into the same layer.
func applyNoFS(unix []string, r restrictions) error {
	if r.pathUnix || r.abstractUnix {
		refer := landlock.AccessFSSet(ll.AccessFSRefer)
		handled := refer
		if r.pathUnix {
			handled |= unixSet
		}
		rules := append(buildRules(grants{unix: unix}), landlock.PathAccess(refer, "/"))
		return restrict(handled, rules, false, r.scoped())
	}
	if r.scoped() == 0 {
		return nil
	}
	cfg, err := landlock.NewConfig(r.scoped())
	if err != nil {
		return err
	}
	return cfg.RestrictScoped()
}

func restrict(handled landlock.AccessFSSet, rules []landlock.Rule, bestEffort bool, scoped landlock.ScopedSet) error {
	args := []any{handled}
	if scoped != 0 {
		args = append(args, scoped)
	}
	cfg, err := landlock.NewConfig(args...)
	if err != nil {
		return err
	}
	c := *cfg
	if bestEffort {
		c = c.BestEffort()
	}
	if scoped != 0 {
		return c.Restrict(rules...)
	}
	return c.RestrictPaths(rules...)
}
