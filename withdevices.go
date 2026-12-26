package main

// claustrum with-devices: runs a command whose opens of matching devices are
// answered by the opener. Not built yet.

import (
	"fmt"
	"os"
)

// withDevices is `claustrum with-devices`; args are all that follows that word,
// the "--" included.
func withDevices(args []string) int {
	fmt.Fprintln(os.Stderr, "claustrum: with-devices: not built yet")
	return exitUsage
}

// supervisorMain is the process behind the private first argument
// claustrum-supervisor; what it needs comes over descriptor 3.
func supervisorMain() int {
	fmt.Fprintln(os.Stderr, "claustrum: claustrum-supervisor: not built yet")
	return exitUsage
}

// programMain is the process behind the private first argument claustrum-program;
// args are all that follows that word.
func programMain(args []string) int {
	fmt.Fprintln(os.Stderr, "claustrum: claustrum-program: not built yet")
	return exitUsage
}

// probeDevices is `claustrum probe-devices`: it says whether device patterns can
// work here, and exits 0 either way.
func probeDevices() int {
	fmt.Println("devices: unavailable: not built yet")
	return 0
}
