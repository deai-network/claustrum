package main

import (
	"os"

	"github.com/landlock-lsm/go-landlock/landlock"
)

// grants holds the path lists for each access mode, as parsed from the CLI.
type grants struct {
	ro  []string
	rox []string
	rw  []string
	rwx []string
	// list are folders whose names, and those in the folders below, can be
	// listed, and nothing more.
	list []string
	// unix are sockets, or folders of sockets, that stay reachable under
	// --scope-unix. Left empty when the path socket right is not in use: the
	// kernel rejects a rule for a right that is not handled.
	unix []string
}

// effectiveSet returns the access set to grant on path: the full requested set
// for a directory, or only the file-applicable rights for a non-directory.
// Directory-only rights (read_dir, remove_*, make_*, refer) on a regular file
// are rejected by the kernel, so they must be masked off. A path that cannot be
// stat'd (missing, or unreadable parent) keeps the full set; the rule carries
// IgnoreIfMissing, so a truly-missing path is dropped at restrict time anyway.
func effectiveSet(set landlock.AccessFSSet, path string) landlock.AccessFSSet {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return set
	}
	return set & fileRights
}

// buildRules converts grants into Landlock rules. Missing paths are ignored so
// allowlisting an optional path never hard-fails. Non-directory paths get only
// the file-applicable subset of their mode's rights (directory-only rights on a
// regular file are a kernel error).
func buildRules(g grants) []landlock.Rule {
	var rules []landlock.Rule
	add := func(set landlock.AccessFSSet, paths []string) {
		for _, p := range paths {
			rules = append(rules, landlock.PathAccess(effectiveSet(set, p), p).IgnoreIfMissing())
		}
	}
	add(roSet, g.ro)
	add(roxSet, g.rox)
	add(rwSet, g.rw)
	add(rwxSet, g.rwx)
	add(listSet, g.list)
	for _, p := range g.unix {
		rules = append(rules, landlock.PathAccess(unixSet, p).IgnoreIfMissing())
	}
	return rules
}
