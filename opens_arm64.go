package main

import "golang.org/x/sys/unix"

// The calls of this machine that open a file by name: it has neither open nor
// creat. 32-bit programs use another convention, and the filter leaves them
// alone.
func init() {
	openArch = unix.AUDIT_ARCH_AARCH64
	openCalls = map[uint32]openKind{
		unix.SYS_OPENAT:  kindOpenat,
		unix.SYS_OPENAT2: kindOpenat2,
	}
}
