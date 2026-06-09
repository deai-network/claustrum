package main

import (
	"testing"

	"github.com/landlock-lsm/go-landlock/landlock"
	ll "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

func TestAccessSets(t *testing.T) {
	exec := landlock.AccessFSSet(ll.AccessFSExecute)
	write := landlock.AccessFSSet(ll.AccessFSWriteFile)

	// roSet: readable, NOT executable, NOT writable
	if roSet&exec != 0 {
		t.Errorf("roSet must not grant execute")
	}
	if roSet&write != 0 {
		t.Errorf("roSet must not grant write")
	}
	// roxSet: read + execute, NOT writable
	if roxSet&exec == 0 {
		t.Errorf("roxSet must grant execute")
	}
	if roxSet&write != 0 {
		t.Errorf("roxSet must not grant write")
	}
	// rwSet: read + write, NOT executable
	if rwSet&write == 0 {
		t.Errorf("rwSet must grant write")
	}
	if rwSet&exec != 0 {
		t.Errorf("rwSet must not grant execute")
	}
	// rwxSet: read + write + execute
	if rwxSet&exec == 0 || rwxSet&write == 0 {
		t.Errorf("rwxSet must grant write and execute")
	}
	// handledFS is the union and must not include ioctl-dev
	if handledFS&landlock.AccessFSSet(ll.AccessFSIoctlDev) != 0 {
		t.Errorf("handledFS must not handle ioctl-dev (leave device ioctl unrestricted)")
	}
	if handledFS != roSet|roxSet|rwSet|rwxSet {
		t.Errorf("handledFS must equal the union of all mode sets")
	}
}
