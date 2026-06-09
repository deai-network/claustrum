package main

import (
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
		return exitNotFound, err
	}
	// syscall.Exec replaces the process image; it returns only on error.
	err = syscall.Exec(path, args, os.Environ())
	return exitExecFail, err
}
