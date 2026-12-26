package main

import (
	"github.com/landlock-lsm/go-landlock/landlock"
	ll "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

// Component rights. Refer (cross-directory rename/link) and Truncate are
// included with write so renames and truncations work inside writable trees;
// on kernels too old to support them, --best-effort masks them off.
const (
	readRights  = landlock.AccessFSSet(ll.AccessFSReadFile | ll.AccessFSReadDir)
	execRight   = landlock.AccessFSSet(ll.AccessFSExecute)
	writeRights = landlock.AccessFSSet(
		ll.AccessFSWriteFile | ll.AccessFSRemoveDir | ll.AccessFSRemoveFile |
			ll.AccessFSMakeChar | ll.AccessFSMakeDir | ll.AccessFSMakeReg |
			ll.AccessFSMakeSock | ll.AccessFSMakeFifo | ll.AccessFSMakeBlock |
			ll.AccessFSMakeSym | ll.AccessFSRefer | ll.AccessFSTruncate)
)

// Per-mode access sets, one per CLI grant flag.
const (
	roSet  = readRights                           // --ro
	roxSet = readRights | execRight               // --rox
	rwSet  = readRights | writeRights             // --rw
	rwxSet = readRights | writeRights | execRight // --rwx
)

// listSet lists folders and nothing else: what a launch with device patterns gets
// on /dev.
const listSet = landlock.AccessFSSet(ll.AccessFSReadDir)

// handledFS is the full set of rights the ruleset governs. Deliberately excludes
// AccessFSIoctlDev so device ioctls remain unrestricted.
const handledFS = roSet | roxSet | rwSet | rwxSet

// unixSet is the right to connect or send to a path socket whose server is
// outside the sandbox. It is handled only with --scope-unix, and granted only by
// --unix.
const unixSet = landlock.AccessFSSet(ll.AccessFSResolveUnix)

// fileRights are the access rights that apply to a NON-directory path (regular
// file, device node, socket, fifo). The remaining bits in a set (read_dir,
// remove_*, make_*, refer) are directory-only: the kernel rejects a rule that
// grants them on a regular file ("inconsistent access rights ... on a regular
// file"). For a non-directory we intersect the requested set with this mask.
const fileRights = landlock.AccessFSSet(
	ll.AccessFSExecute | ll.AccessFSReadFile | ll.AccessFSWriteFile | ll.AccessFSTruncate)
