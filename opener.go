package main

// The opener: a process outside the sandbox that opens matching devices. Not
// built yet.

import (
	"errors"
	"fmt"
	"os"
)

// startOpener starts an opener for the patterns, with its socket in dir, and
// returns the value of CLAUSTRUM_DEVICES. It prints nothing: the caller does.
func startOpener(ps []devPattern, dir string) (env string, err error) {
	return "", errors.New("not built yet")
}

// openerMain is the process behind the private first argument claustrum-opener;
// what it needs comes over descriptor 3.
func openerMain() int {
	fmt.Fprintln(os.Stderr, "claustrum: claustrum-opener: not built yet")
	return exitUsage
}
