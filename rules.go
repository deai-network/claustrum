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
