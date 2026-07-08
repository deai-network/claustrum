package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// execCommand resolves args[0] on PATH and replaces the current process with it,
// passing the environment through unchanged. It only returns on failure, with an
// appropriate exit code. Callers must apply the sandbox BEFORE calling this so
// the command inherits the restriction.
func execCommand(args []string) (int, error) {
	path, err := exec.LookPath(args[0])
	if err != nil {
		return exitNotFound, fmt.Errorf("resolve %q on PATH: %w", args[0], err)
	}
	// syscall.Exec replaces the process image; it returns only on error. Name the
	// path — a bare errno ("permission denied") gives the operator no clue WHICH
	// path claustrum was denied.
	err = syscall.Exec(path, args, os.Environ())
	if errors.Is(err, syscall.EACCES) {
		// EACCES on exec almost always means the target's REAL path (after
		// symlink resolution) is not covered by any granted directory — Landlock
		// denies the execute. Name it and hint at the usual cause.
		return exitExecFail, fmt.Errorf(
			"exec %s: %w — its real path (after symlink resolution) is not inside any granted directory",
			path, err)
	}
	return exitExecFail, fmt.Errorf("exec %s: %w", path, err)
}
