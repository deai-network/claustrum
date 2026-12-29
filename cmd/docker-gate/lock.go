// lock.go: "start", "stop" and "end" of one record take turns, so that no
// "serve" is made beside another that nothing would end.

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// lockWait is how long "start" and "stop" wait for another of the three.
var lockWait = clearWait + readyWait + 5*time.Second

// lockPath is the file beside R whose lock is taken.
func lockPath(record string) string { return record + ".lock" }

// lockRecord takes the lock and returns what gives it back. It waits wait at
// most and then goes on without it, as it does where no lock can be had: a
// command that does nothing would be worse than two at once.
func lockRecord(record string, wait time.Duration) (unlock func()) {
	none := func() {}
	path := lockPath(record)
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return none
	}
	for end := time.Now().Add(wait); ; time.Sleep(20 * time.Millisecond) {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return none
		}
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			// "end" removes the file: the lock holds only for the one there
			mine, err1 := f.Stat()
			there, err2 := os.Stat(path)
			if err1 == nil && err2 == nil && os.SameFile(mine, there) {
				return func() { f.Close() }
			}
		}
		f.Close()
		if time.Now().After(end) {
			return none
		}
	}
}
