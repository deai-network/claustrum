package main

import (
	"os"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// The folder that "fill" reads belongs to the agent: what its names lead to can
// be anything, and can be exchanged while it is read. So a file is opened one
// name at a time, each in the folder that was opened before it, no link is
// followed, and only what the opened file itself says is believed.

// opening is called before each step of opening a file; tests exchange what is
// there.
var opening = func(name string) {}

// openFolder opens the folder that --folder names. It is the engine's word, so
// it may be reached through links.
func openFolder(dir string) (int, error) {
	return unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
}

// openBelow opens the file name, a path with no "..", below the folder root:
// false when there is no plain file of this size to be had that way.
func openBelow(root int, name string, size int64) (*os.File, bool) {
	steps := slices.DeleteFunc(strings.Split(name, "/"), func(s string) bool { return s == "" || s == "." })
	if len(steps) == 0 {
		return nil, false
	}
	dir := root
	defer func() {
		if dir != root {
			unix.Close(dir)
		}
	}()
	for _, step := range steps[:len(steps)-1] {
		opening(step)
		next, err := unix.Openat(dir, step, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, false
		}
		if dir != root {
			unix.Close(dir)
		}
		dir = next
	}
	last := steps[len(steps)-1]
	opening(last)
	// O_NONBLOCK: opening a pipe that nobody writes to doesn't wait
	fd, err := unix.Openat(dir, last, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, false
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size != size {
		unix.Close(fd)
		return nil, false
	}
	return os.NewFile(uintptr(fd), "file"), true
}
