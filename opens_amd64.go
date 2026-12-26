package main

import "golang.org/x/sys/unix"

// The calls of this machine that open a file by name. x32 and 32-bit programs
// use other numbers or another convention, and the filter leaves them alone.
func init() {
	openArch = unix.AUDIT_ARCH_X86_64
	openCalls = map[uint32]openKind{
		unix.SYS_OPEN:    kindOpen,
		unix.SYS_CREAT:   kindCreat,
		unix.SYS_OPENAT:  kindOpenat,
		unix.SYS_OPENAT2: kindOpenat2,
	}
}
