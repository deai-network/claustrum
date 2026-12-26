package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// inDir is a pattern whose folder lies outside /dev, which parseDevPattern
// refuses: it lets the check of what was opened be tried on files of every kind.
func inDir(dir, name string, write bool) []devPattern {
	return []devPattern{{dir: dir, name: name, write: write}}
}

// needDevice skips where this process cannot open the device itself.
func needDevice(t *testing.T, name string) {
	t.Helper()
	fd, err := unix.Open(name, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("%s cannot be opened here: %v", name, err)
	}
	unix.Close(fd)
}

func wantRefused(t *testing.T, ps []devPattern, name string, flags uint32, want syscall.Errno) {
	t.Helper()
	fd, errno := openDevice(ps, name, flags)
	if fd >= 0 {
		unix.Close(fd)
		t.Errorf("%s (flags %#x): opened, want %v", name, flags, want)
		return
	}
	if errno != want {
		t.Errorf("%s (flags %#x): %v, want %v", name, flags, errno, want)
	}
}

func TestOpenDeviceRefusesWhatIsNoCharacterDevice(t *testing.T) {
	d := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(d, "cam-file"), []byte("x"), 0o600))
	must(unix.Mkfifo(filepath.Join(d, "cam-fifo"), 0o600))
	must(os.Mkdir(filepath.Join(d, "cam-folder"), 0o700))
	must(os.Symlink("/dev/null", filepath.Join(d, "cam-link")))
	must(os.Symlink("/dev/null", filepath.Join(d, "other-link")))
	must(os.Symlink("/dev", filepath.Join(d, "sub")))
	sock, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	must(err)
	defer unix.Close(sock)
	t.Chdir(d) // a socket's path may not be long
	must(unix.Bind(sock, &unix.SockaddrUnix{Name: "cam-sock"}))

	ps := inDir(d, "cam*", true)
	for _, name := range []string{"cam-file", "cam-fifo", "cam-folder", "cam-link", "cam-sock"} {
		for _, flags := range []uint32{unix.O_RDONLY, unix.O_RDWR, unix.O_RDONLY | unix.O_NONBLOCK, unix.O_CREAT | unix.O_EXCL | unix.O_RDWR} {
			wantRefused(t, ps, filepath.Join(d, name), flags, unix.EACCES)
		}
	}
	// A link in a folder on the way is not followed either.
	wantRefused(t, inDir(d+"/sub", "nul*", true), d+"/sub/null", unix.O_RDONLY, unix.EACCES)
	// What is not there is what the open itself would say.
	wantRefused(t, ps, filepath.Join(d, "cam-gone"), unix.O_RDONLY, unix.ENOENT)
	wantRefused(t, ps, filepath.Join(d, "cam-gone"), unix.O_CREAT|unix.O_RDWR, unix.ENOENT)
	// A name that no pattern matches is not looked at.
	wantRefused(t, ps, filepath.Join(d, "other-link"), unix.O_RDONLY, unix.EACCES)
	wantRefused(t, ps, filepath.Join(d, "gone"), unix.O_RDONLY, unix.EACCES)
}

func TestOpenDeviceRefusesABlockDevice(t *testing.T) {
	found := ""
	filepath.WalkDir("/dev", func(p string, e fs.DirEntry, err error) error {
		if err == nil && e.Type()&(fs.ModeDevice|fs.ModeCharDevice) == fs.ModeDevice {
			found = p
			return fs.SkipAll
		}
		return nil
	})
	if found == "" {
		t.Skip("no block device can be seen here")
	}
	wantRefused(t, inDir(filepath.Dir(found), filepath.Base(found), false), found, unix.O_RDONLY, unix.EACCES)
}

// Names through /proc are refused by the walk, also where a pattern would hold.
func TestOpenDeviceRefusesNamesThroughProc(t *testing.T) {
	t.Chdir("/dev")
	for _, dir := range []string{"/proc/self/root/dev", "/proc/" + strconv.Itoa(os.Getpid()) + "/root/dev", "/proc/self/cwd"} {
		wantRefused(t, inDir(dir, "nul*", true), dir+"/null", unix.O_RDWR, unix.EACCES)
		wantRefused(t, []devPattern{mustPattern(t, "/dev/nul*", true)}, dir+"/null", unix.O_RDWR, unix.EACCES)
	}
}

func TestOpenDeviceOpensACharacterDevice(t *testing.T) {
	needDevice(t, "/dev/full")
	ps := []devPattern{mustPattern(t, "/dev/ful*", true)}
	for _, c := range []struct{ ask, got int }{
		{unix.O_RDONLY, unix.O_RDONLY},
		{unix.O_WRONLY | unix.O_APPEND, unix.O_WRONLY | unix.O_APPEND},
		{unix.O_RDWR | unix.O_NONBLOCK, unix.O_RDWR | unix.O_NONBLOCK},
		{unix.O_RDWR | unix.O_SYNC, unix.O_RDWR | unix.O_SYNC},
		{unix.O_RDWR | unix.O_CREAT | unix.O_TRUNC, unix.O_RDWR},
	} {
		fd, errno := openDevice(ps, "/dev/full", uint32(c.ask))
		if errno != 0 || fd < 0 {
			t.Fatalf("flags %#x: %v", c.ask, errno)
		}
		fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
		if mask := unix.O_ACCMODE | unix.O_APPEND | unix.O_NONBLOCK | unix.O_SYNC; err != nil || fl&mask != c.got {
			t.Errorf("flags %#x: the file has %#x, want %#x", c.ask, fl&mask, c.got)
		}
		if fdfl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil || fdfl&unix.FD_CLOEXEC == 0 {
			t.Errorf("flags %#x: not closed on exec", c.ask)
		}
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil || st.Rdev != unix.Mkdev(1, 7) {
			t.Errorf("flags %#x: not /dev/full", c.ask)
		}
		unix.Close(fd)
	}
	wantRefused(t, ps, "/dev/full", unix.O_CREAT|unix.O_EXCL|unix.O_RDWR, unix.EEXIST)
	wantRefused(t, ps, "/dev/zero", unix.O_RDONLY, unix.EACCES)

	ro := []devPattern{mustPattern(t, "/dev/ful*", false)}
	for _, flags := range []uint32{unix.O_WRONLY, unix.O_RDWR, unix.O_RDONLY | unix.O_TRUNC} {
		wantRefused(t, ro, "/dev/full", flags, unix.EACCES)
	}
	if fd, errno := openDevice(ro, "/dev/full", unix.O_RDONLY); errno != 0 {
		t.Errorf("read-only: %v", errno)
	} else {
		unix.Close(fd)
	}
}

// While another thread swaps folders and links under the names asked for,
// nothing but a character device under its own name may ever be opened. Here
// there is none such, so nothing may be opened.
func TestOpenDeviceWhileNamesAreSwapped(t *testing.T) {
	d := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// d/sub is by turns a link to /dev and a folder with a file "null";
	// d/sub2/null is by turns a link to /dev/null and a fifo.
	must(os.Mkdir(filepath.Join(d, "folder"), 0o700))
	must(os.WriteFile(filepath.Join(d, "folder", "null"), nil, 0o600))
	must(os.Symlink("/dev", filepath.Join(d, "sub")))
	must(os.Mkdir(filepath.Join(d, "sub2"), 0o700))
	must(os.Symlink("/dev/null", filepath.Join(d, "sub2", "null")))
	must(unix.Mkfifo(filepath.Join(d, "fifo"), 0o600))

	var stop atomic.Bool
	done := make(chan error)
	go func() {
		for !stop.Load() {
			for _, pair := range [][2]string{{"sub", "folder"}, {"sub2/null", "fifo"}} {
				if err := unix.Renameat2(unix.AT_FDCWD, filepath.Join(d, pair[0]), unix.AT_FDCWD, filepath.Join(d, pair[1]), unix.RENAME_EXCHANGE); err != nil {
					done <- err
					return
				}
			}
		}
		done <- nil
	}()
	ps := append(inDir(d+"/sub", "nul*", true), inDir(d+"/sub2", "nul*", true)...)
	var asked int
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && !t.Failed(); asked++ {
		for _, name := range []string{d + "/sub/null", d + "/sub2/null"} {
			if fd, _ := openDevice(ps, name, unix.O_RDONLY|unix.O_NONBLOCK); fd >= 0 {
				target, _ := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
				unix.Close(fd)
				t.Errorf("%s: opened %s", name, target)
			}
		}
	}
	stop.Store(true)
	if err := <-done; err != nil && !errors.Is(err, unix.ENOENT) {
		t.Fatal(err)
	}
	t.Logf("asked %d times", asked)
}
