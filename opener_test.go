package main

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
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

// ---- the serving of requests ----

var openerTestSecret = secret{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

// served starts o on a socket of its own and returns its address.
func serveForTest(t *testing.T, o *opener) string {
	t.Helper()
	// An abstract name: the serving does not care how the socket was named.
	name := "@claustrum-test-" + strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	l, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: name, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { o.serve(l); close(done) }()
	t.Cleanup(func() {
		l.Close()
		<-done
	})
	return name
}

func dialOpener(t *testing.T, sock string) int {
	t.Helper()
	c, err := unix.Socket(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(c) })
	if err := unix.Connect(c, &unix.SockaddrUnix{Name: sock}); err != nil {
		t.Fatal(err)
	}
	// No test waits for ever.
	unix.SetsockoptTimeval(c, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 5})
	return c
}

// answer reads one answer: the errno, the bytes after it and the descriptors.
// closed is true when the other side ended the connection instead.
func openerAnswer(t *testing.T, c int) (errno syscall.Errno, rest string, fds []int, closed bool) {
	t.Helper()
	b, oob := make([]byte, 1<<16), make([]byte, 1024)
	n, oobn, _, _, err := unix.Recvmsg(c, b, oob, unix.MSG_CMSG_CLOEXEC)
	for err == unix.EINTR { // a socket with a timeout is not restarted by itself
		n, oobn, _, _, err = unix.Recvmsg(c, b, oob, unix.MSG_CMSG_CLOEXEC)
	}
	if err == unix.ECONNRESET || (err == nil && n == 0) {
		return 0, "", nil, true
	}
	if err != nil || n < 4 {
		t.Fatalf("answer: %d bytes, %v", n, err)
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		got, err := unix.ParseUnixRights(&m)
		if err != nil {
			t.Fatal(err)
		}
		fds = append(fds, got...)
	}
	return syscall.Errno(int32(binary.LittleEndian.Uint32(b))), string(b[4:n]), fds, false
}

func askOpener(t *testing.T, c int, s secret, flags uint32, path string) (syscall.Errno, string, []int, bool) {
	t.Helper()
	if _, err := unix.Write(c, encodeRequest(s, flags, path)); err != nil {
		t.Fatal(err)
	}
	return openerAnswer(t, c)
}

// wantOpenerAnswer asks and expects errno with no descriptor.
func wantOpenerAnswer(t *testing.T, c int, flags uint32, path string, want syscall.Errno) {
	t.Helper()
	errno, _, fds, closed := askOpener(t, c, openerTestSecret, flags, path)
	for _, fd := range fds {
		unix.Close(fd)
	}
	if closed || errno != want || len(fds) != 0 {
		t.Errorf("%s: errno %v, %d descriptors, closed %v; want %v", path, errno, len(fds), closed, want)
	}
}

func openDescriptors(t *testing.T, pid string) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/" + pid + "/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// openerFakeOpen stands for openDevice: "/ok" gives a descriptor of /dev/null, "/hang"
// waits until release is closed.
func openerFakeOpen(running, peak *atomic.Int32, release chan struct{}) func([]devPattern, string, uint32) (int, syscall.Errno) {
	return func(_ []devPattern, path string, _ uint32) (int, syscall.Errno) {
		switch path {
		case "/ok":
			fd, err := unix.Open("/dev/null", unix.O_RDONLY|unix.O_CLOEXEC, 0)
			if err != nil {
				return -1, errnoOf(err)
			}
			return fd, 0
		case "/hang":
			n := running.Add(1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			<-release
			running.Add(-1)
			return -1, unix.EIO
		}
		return -1, unix.ENXIO
	}
}

func fakedOpener(t *testing.T) (*opener, string, func() int32, chan struct{}) {
	t.Helper()
	var running, peak atomic.Int32
	release := make(chan struct{})
	o := newOpener([]devPattern{mustPattern(t, "/dev/ful*", true), mustPattern(t, "/dev/ptm?", false)}, openerTestSecret)
	o.open = openerFakeOpen(&running, &peak, release)
	return o, serveForTest(t, o), peak.Load, release
}

func TestServeAnswers(t *testing.T) {
	_, sock, _, _ := fakedOpener(t)
	c := dialOpener(t, sock)

	errno, rest, fds, _ := askOpener(t, c, openerTestSecret, flagsWhich, "")
	if errno != 0 || rest != "rw /dev/ful*\nro /dev/ptm?\n" || len(fds) != 0 {
		t.Errorf("which: %v %q %d", errno, rest, len(fds))
	}
	errno, rest, fds, _ = askOpener(t, c, openerTestSecret, unix.O_RDONLY, "/ok")
	if errno != 0 || rest != "" || len(fds) != 1 {
		t.Fatalf("ok: %v %q %d descriptors", errno, rest, len(fds))
	}
	unix.Close(fds[0])
	// The errno of the open, and the connection goes on.
	wantOpenerAnswer(t, c, unix.O_RDONLY, "/other", unix.ENXIO)
}

func TestServeRefuses(t *testing.T) {
	_, sock, _, _ := fakedOpener(t)

	wrong := openerTestSecret
	wrong[15] ^= 1
	for name, b := range map[string][]byte{
		"wrong secret":        encodeRequest(wrong, unix.O_RDONLY, "/ok"),
		"wrong secret, which": encodeRequest(wrong, flagsWhich, ""),
		"3 bytes":             {1, 2, 3},
		"5000 bytes, wrong":   make([]byte, 5000),
	} {
		c := dialOpener(t, sock)
		if _, err := unix.Write(c, b); err != nil {
			t.Fatal(err)
		}
		errno, rest, fds, closed := openerAnswer(t, c)
		if closed || errno != unix.EACCES || rest != "" || len(fds) != 0 {
			t.Errorf("%s: %v %q %d closed %v", name, errno, rest, len(fds), closed)
		}
		if _, _, _, closed := openerAnswer(t, c); !closed {
			t.Errorf("%s: the connection stayed open", name)
		}
	}

	c := dialOpener(t, sock)
	long := "/ok" + strings.Repeat("x", 5000)
	for _, path := range []string{long, "/ok\x00", ""} {
		wantOpenerAnswer(t, c, unix.O_RDONLY, path, unix.EACCES)
	}
	wantOpenerAnswer(t, c, flagsWhich, "/ok", unix.EACCES)
	// Longer than the longest request by one, and otherwise as if allowed.
	wantOpenerAnswer(t, c, unix.O_RDONLY, "/"+strings.Repeat("x", maxDevPath), unix.EACCES)
}

func TestServeClientThatLeaves(t *testing.T) {
	_, sock, _, _ := fakedOpener(t)
	before := openDescriptors(t, "self")
	for i := range 200 {
		c, err := unix.Socket(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.Connect(c, &unix.SockaddrUnix{Name: sock}); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 { // before the answer is read
			unix.Write(c, encodeRequest(openerTestSecret, unix.O_RDONLY, "/ok"))
		}
		unix.Close(c)
	}
	c := dialOpener(t, sock)
	_, _, fds, _ := askOpener(t, c, openerTestSecret, unix.O_RDONLY, "/ok")
	if len(fds) != 1 {
		t.Fatal("no answer after clients left")
	}
	unix.Close(fds[0])
	waitDescriptors(t, "self", before+2) // c's two ends
}

// waitDescriptors waits until pid has at most n descriptors.
func waitDescriptors(t *testing.T, pid string, n int) {
	t.Helper()
	var have int
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if have = openDescriptors(t, pid); have <= n {
			return
		}
	}
	t.Errorf("%d descriptors are open, want at most %d", have, n)
}

func TestServeLeavesNoDescriptor(t *testing.T) {
	_, sock, _, _ := fakedOpener(t)
	c := dialOpener(t, sock)
	wantOpenerAnswer(t, c, 0, "/other", unix.ENXIO)
	before := openDescriptors(t, "self")
	for range 2000 {
		_, _, fds, _ := askOpener(t, c, openerTestSecret, unix.O_RDONLY, "/ok")
		if len(fds) != 1 {
			t.Fatal("no descriptor")
		}
		unix.Close(fds[0])
		wantOpenerAnswer(t, c, 0, "/other", unix.ENXIO)
	}
	waitDescriptors(t, "self", before)
}

// A request that hangs holds up no other one; at most 32 are worked on at once.
func TestServeHangingRequests(t *testing.T) {
	_, sock, peak, release := fakedOpener(t)
	var hung []int
	hang := func() {
		c := dialOpener(t, sock)
		if _, err := unix.Write(c, encodeRequest(openerTestSecret, 0, "/hang")); err != nil {
			t.Fatal(err)
		}
		hung = append(hung, c)
	}
	for range maxWorkers - 1 {
		hang()
	}
	c := dialOpener(t, sock)
	wantOpenerAnswer(t, c, 0, "/other", unix.ENXIO)
	for range 9 {
		hang()
	}
	for end := time.Now().Add(3 * time.Second); peak() < maxWorkers && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if peak() != 32 {
		t.Errorf("%d requests were worked on at once, want 32", peak())
	}
	close(release)
	for _, h := range hung {
		if errno, _, _, closed := openerAnswer(t, h); closed || errno != unix.EIO {
			t.Errorf("after the release: %v, closed %v", errno, closed)
		}
	}
}

// A request still waiting for a worker is not opened once its asker has gone.
func TestServeForgetsAnAskerThatLeftTheQueue(t *testing.T) {
	var running, peak, late atomic.Int32
	release := make(chan struct{})
	o := newOpener([]devPattern{mustPattern(t, "/dev/ful*", true)}, openerTestSecret)
	fake := openerFakeOpen(&running, &peak, release)
	o.open = func(ps []devPattern, path string, flags uint32) (int, syscall.Errno) {
		if path == "/late" {
			late.Add(1)
		}
		return fake(ps, path, flags)
	}
	sock := serveForTest(t, o)
	var hung []int
	for range maxWorkers {
		c := dialOpener(t, sock)
		if _, err := unix.Write(c, encodeRequest(openerTestSecret, 0, "/hang")); err != nil {
			t.Fatal(err)
		}
		hung = append(hung, c)
	}
	for end := time.Now().Add(3 * time.Second); peak.Load() < maxWorkers && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	gone, err := unix.Socket(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Connect(gone, &unix.SockaddrUnix{Name: sock}); err != nil {
		t.Fatal(err)
	}
	if _, err := unix.Write(gone, encodeRequest(openerTestSecret, 0, "/late")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	unix.Close(gone)
	close(release)
	for _, h := range hung {
		openerAnswer(t, h)
	}
	time.Sleep(200 * time.Millisecond)
	if n := late.Load(); n != 0 {
		t.Errorf("%d opens for an asker that had gone", n)
	}
}

// Without the secret within 2 s a connection is closed; with it, it may rest.
func TestServeClosesAConnectionWithoutTheSecret(t *testing.T) {
	_, sock, _, _ := fakedOpener(t)
	client := dialOpener(t, sock)
	wantOpenerAnswer(t, client, 0, "/other", unix.ENXIO)
	silent := dialOpener(t, sock)
	start := time.Now()
	if _, _, _, closed := openerAnswer(t, silent); !closed {
		t.Error("the silent connection was answered")
	}
	if d := time.Since(start); d < 1500*time.Millisecond || d > 3*time.Second {
		t.Errorf("closed after %v, want 2 s", d)
	}
	time.Sleep(500 * time.Millisecond)
	wantOpenerAnswer(t, client, 0, "/other", unix.ENXIO)
}

// Why a second opener process could not be started reaches the caller.
func TestStartOpenerSaysWhyTheFirstProcessFailed(t *testing.T) {
	script := filepath.Join(t.TempDir(), "first")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf 'no second process' >&3\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	old := openerExe
	openerExe = script
	defer func() { openerExe = old }()
	_, err := startOpener([]devPattern{mustPattern(t, "/dev/ful*", true)}, socketDir(t))
	if err == nil || !strings.Contains(err.Error(), "no second process") {
		t.Errorf("%v", err)
	}
}

// ---- the opener's own confinement ----

func TestConfineOpener(t *testing.T) {
	requireLandlock(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "socket"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "OPENER_TEST_CONFINE="+dir, "OPENER_TEST_OTHER="+other)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if string(out) != "confined\n" {
		t.Errorf("%s", out)
	}
}

// openerConfineProbe runs in a process of its own: it confines itself as the opener
// does and says what it can still do, which it should not.
func openerConfineProbe(dir, other string) {
	listener, _ := net.Listen("tcp", "127.0.0.1:0")
	if err := confineOpener(dir); err != nil {
		fmt.Println("confine:", err)
		return
	}
	said := func(what string, err error) {
		if !errors.Is(err, fs.ErrPermission) {
			fmt.Printf("%s: %v\n", what, err)
		}
	}
	_, err := os.ReadFile("/etc/hostname")
	said("read a file", err)
	said("write a file", os.WriteFile(other+"/new", nil, 0o600))
	said("write in its folder", os.WriteFile(dir+"/new", nil, 0o600))
	said("remove elsewhere", os.Remove(other))
	said("run a program", exec.Command("/bin/true").Run())
	if listener != nil {
		_, err = net.Dial("tcp", listener.Addr().String())
		said("connect", err)
	}
	if abi, _ := scopeABI(); abi >= 6 {
		said("signal its parent", unix.Kill(os.Getppid(), 0))
	}
	if status, err := os.ReadFile("/proc/self/status"); err != nil || !strings.Contains(string(status), "NoNewPrivs:\t1\n") {
		fmt.Println("no_new_privs is not set", err)
	}
	if err := os.Remove(dir + "/socket"); err != nil {
		fmt.Println("remove its socket:", err)
	}
	fmt.Println("confined")
}

func init() {
	if dir := os.Getenv("OPENER_TEST_CONFINE"); dir != "" {
		openerConfineProbe(dir, os.Getenv("OPENER_TEST_OTHER"))
		os.Exit(0)
	}
}

// ---- the opener as a process ----

// The test binary stands for claustrum: it is what startOpener starts anew, and
// with OPENER_TEST_START it is a launch that starts an opener.
func init() {
	if len(os.Args) > 1 && os.Args[1] == openerCommand {
		os.Exit(openerMain())
	}
	if dir := os.Getenv("OPENER_TEST_START"); dir != "" {
		openerLaunch(dir)
		os.Exit(0)
	}
}

// openerLaunch starts an opener, prints its address, and does what it is told
// on stdin: "exec" replaces it with another program, as claustrum does.
func openerLaunch(dir string) {
	p, err := parseDevPattern("/dev/ful*", true)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	env, err := startOpener([]devPattern{p}, dir)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(env)
	var what string
	fmt.Scanln(&what)
	if what == "exec" {
		err = syscall.Exec("/bin/cat", []string{"cat"}, nil)
		fmt.Println("error:", err)
	}
}

type launch struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    *bufio.Reader
	sock   string
	secret secret
	pid    string // the opener's
}

// startLaunch runs a launch with an opener in dir, and finds the opener.
func startLaunch(t *testing.T, dir string, extra ...*os.File) *launch {
	t.Helper()
	l := &launch{cmd: exec.Command(os.Args[0])}
	l.cmd.Env = append(os.Environ(), "OPENER_TEST_START="+dir)
	l.cmd.Stderr = os.Stderr
	l.cmd.ExtraFiles = extra
	var err error
	if l.in, err = l.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	out, err := l.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	l.out = bufio.NewReader(out)
	before := openerProcesses(t)
	if err := l.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		l.cmd.Process.Kill()
		l.cmd.Wait()
	})
	line, err := l.out.ReadString('\n')
	if err != nil || strings.HasPrefix(line, "error:") {
		t.Fatalf("launch: %q %v", line, err)
	}
	sock, hexed, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "#")
	raw, err := hex.DecodeString(hexed)
	if !ok || err != nil || len(raw) != len(l.secret) {
		t.Fatalf("address %q", line)
	}
	l.sock = sock
	copy(l.secret[:], raw)
	if !regexp.MustCompile(`^dev-[0-9a-f]{16}\.sock$`).MatchString(filepath.Base(sock)) || filepath.Dir(sock) != dir {
		t.Fatalf("socket %q", sock)
	}
	for pid := range openerProcesses(t) {
		if !before[pid] {
			if l.pid != "" {
				t.Fatalf("two new openers: %s, %s", l.pid, pid)
			}
			l.pid = pid
		}
	}
	if l.pid == "" {
		t.Fatal("no opener process")
	}
	return l
}

// openerProcesses are the running openers that a test of this binary started.
func openerProcesses(t *testing.T) map[string]bool {
	t.Helper()
	found := map[string]bool{}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		line, err := os.ReadFile("/proc/" + e.Name() + "/cmdline")
		if err == nil && string(line) == openerName+"\x00"+openerCommand+"\x00" {
			found[e.Name()] = true
		}
	}
	return found
}

// stillRuns reports whether pid is a process that has not ended (a zombie has).
func stillRuns(pid string) bool {
	stat, err := os.ReadFile("/proc/" + pid + "/stat")
	if err != nil {
		return false
	}
	_, after, _ := strings.Cut(string(stat), ") ")
	return !strings.HasPrefix(after, "Z")
}

func wantEnd(t *testing.T, l *launch) {
	t.Helper()
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Lstat(l.sock); errors.Is(err, fs.ErrNotExist) && !stillRuns(l.pid) {
			return
		}
	}
	_, err := os.Lstat(l.sock)
	t.Errorf("after 2 s: opener running %v, socket: %v", stillRuns(l.pid), err)
}

// socketDir is a folder whose sockets have a path of at most 107 bytes.
func socketDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "o")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	if len(d)+len("/dev-0123456789abcdef.sock") > 107 {
		t.Skip("TMPDIR is too long for a socket")
	}
	return d
}

func TestStartOpenerFails(t *testing.T) {
	ps := []devPattern{mustPattern(t, "/dev/ful*", true)}
	long := filepath.Join(t.TempDir(), strings.Repeat("x", 100))
	if err := os.Mkdir(long, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"path too long": long, "no folder": "/nowhere/at/all"} {
		env, err := startOpener(ps, dir)
		if err == nil || env != "" {
			t.Errorf("%s: %q %v", name, env, err)
		} else {
			t.Logf("%s: %v", name, err)
		}
	}
	if left, err := os.ReadDir(long); err != nil || len(left) != 0 {
		t.Errorf("left behind: %v %v", left, err)
	}
}

// The process: what it holds, where it stands, and how it looks.
func TestOpenerProcess(t *testing.T) {
	dir := socketDir(t)
	// A descriptor that the launch inherited from its caller, and that is not
	// closed on exec.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	l := startLaunch(t, dir, w, w, w)
	w.Close()

	read := func(name string) string {
		s, err := os.ReadFile("/proc/" + l.pid + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(s)
	}
	for _, fd := range []string{"0", "1", "2"} {
		if to, err := os.Readlink("/proc/" + l.pid + "/fd/" + fd); to != "/dev/null" {
			t.Errorf("descriptor %s: %q %v", fd, to, err)
		}
	}
	pipe, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(int(r.Fd())))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir("/proc/" + l.pid + "/fd")
	if err != nil {
		t.Fatal(err)
	}
	sockets := 0
	for _, e := range entries {
		to, _ := os.Readlink("/proc/" + l.pid + "/fd/" + e.Name())
		if to == pipe {
			t.Errorf("descriptor %s is the caller's pipe", e.Name())
		}
		if strings.HasPrefix(to, "socket:") {
			sockets++
		}
		t.Log(e.Name(), to)
	}
	if sockets != 1 {
		t.Errorf("%d sockets, want the listening one only", sockets)
	}
	if cwd, err := os.Readlink("/proc/" + l.pid + "/cwd"); cwd != "/" {
		t.Errorf("working folder %q %v", cwd, err)
	}
	_, after, _ := strings.Cut(read("stat"), ") ")
	f := strings.Fields(after) // state ppid pgrp session tty
	// An orphan goes to the first process, which in a container may be this test.
	if f[1] == strconv.Itoa(l.cmd.Process.Pid) || (f[1] == strconv.Itoa(os.Getpid()) && os.Getpid() != 1) {
		t.Errorf("parent %s: a child of the launch", f[1])
	}
	if f[3] != l.pid || f[4] != "0" {
		t.Errorf("session %s, terminal %s", f[3], f[4])
	}
	if env := read("environ"); env != "" {
		t.Errorf("environment %q", env)
	}
	if !strings.Contains(read("status"), "NoNewPrivs:\t1\n") {
		t.Error("no_new_privs is not set")
	}
	// What plain ps and top show.
	if comm := read("comm"); comm != "claustrum-dev\n" {
		t.Errorf("command name %q", comm)
	}
	var st unix.Stat_t
	if err := unix.Lstat(l.sock, &st); err != nil || st.Mode != unix.S_IFSOCK|0o600 {
		t.Errorf("socket mode %o %v", st.Mode, err)
	}
	// The launch ends: its caller reads to the end of the pipe at once.
	io.WriteString(l.in, "\n")
	r.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadAll(r); err != nil {
		t.Error("the pipe stayed open:", err)
	}
	l.cmd.Wait()
	wantEnd(t, l)
}

func TestOpenerEnds(t *testing.T) {
	t.Run("the launch exits", func(t *testing.T) {
		l := startLaunch(t, socketDir(t))
		io.WriteString(l.in, "\n")
		l.cmd.Wait()
		wantEnd(t, l)
	})
	t.Run("the launch is killed", func(t *testing.T) {
		l := startLaunch(t, socketDir(t))
		l.cmd.Process.Signal(syscall.SIGKILL)
		wantEnd(t, l) // while the launch is not waited for yet
	})
	t.Run("the launch becomes another program", func(t *testing.T) {
		l := startLaunch(t, socketDir(t))
		io.WriteString(l.in, "exec\n")
		io.WriteString(l.in, "echoed\n")
		if line, err := l.out.ReadString('\n'); line != "echoed\n" {
			t.Fatalf("%q %v", line, err)
		}
		time.Sleep(200 * time.Millisecond)
		c := dialOpener(t, l.sock)
		if errno, _, _, closed := askOpener(t, c, l.secret, flagsWhich, ""); errno != 0 || closed {
			t.Fatalf("the opener ended with the exec: %v %v", errno, closed)
		}
		l.in.Close()
		l.cmd.Wait()
		wantEnd(t, l)
	})
	t.Run("SIGTERM", func(t *testing.T) {
		l := startLaunch(t, socketDir(t))
		pid, err := strconv.Atoi(l.pid)
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.Kill(pid, unix.SIGTERM); err != nil {
			t.Fatal(err)
		}
		wantEnd(t, l)
	})
}

func TestOpenerWithItsSocketReplaced(t *testing.T) {
	l := startLaunch(t, socketDir(t))
	c := dialOpener(t, l.sock)
	wantAddressed := func() {
		t.Helper()
		if errno, rest, _, closed := askOpener(t, c, l.secret, flagsWhich, ""); errno != 0 || rest != "rw /dev/ful*\n" || closed {
			t.Errorf("which: %v %q %v", errno, rest, closed)
		}
	}
	wantAddressed()
	if err := os.Remove(l.sock); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	wantAddressed()
	io.WriteString(l.in, "\n")
	l.cmd.Wait()
	for end := time.Now().Add(2 * time.Second); stillRuns(l.pid) && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	if stillRuns(l.pid) {
		t.Error("the opener did not end")
	}
	if _, err := os.Lstat(l.sock); err != nil {
		t.Error("what took the socket's place is gone:", err)
	}
}

func TestTwoOpenersInOneFolder(t *testing.T) {
	dir := socketDir(t)
	a, b := startLaunch(t, dir), startLaunch(t, dir)
	if a.sock == b.sock || a.secret == b.secret {
		t.Fatal("not apart")
	}
	// The secret of one does not serve at the other.
	if errno, _, _, _ := askOpener(t, dialOpener(t, a.sock), b.secret, flagsWhich, ""); errno != unix.EACCES {
		t.Error("another launch's secret:", errno)
	}
	io.WriteString(a.in, "\n")
	a.cmd.Wait()
	wantEnd(t, a)
	if errno, _, _, closed := askOpener(t, dialOpener(t, b.sock), b.secret, flagsWhich, ""); errno != 0 || closed {
		t.Error("the other one:", errno, closed)
	}
}

// Devices through the opener's socket. /dev/full stands for a device.
func TestOpenerOpens(t *testing.T) {
	needDevice(t, "/dev/full")
	l := startLaunch(t, socketDir(t))
	c := dialOpener(t, l.sock)
	askOpener(t, c, l.secret, flagsWhich, "") // the connection is taken now
	before := openDescriptors(t, l.pid)

	for i := range 3000 {
		errno, _, fds, closed := askOpener(t, c, l.secret, unix.O_RDWR, "/dev/full")
		if errno != 0 || closed || len(fds) != 1 {
			t.Fatalf("%v, %d descriptors, closed %v", errno, len(fds), closed)
		}
		if i == 0 {
			if _, err := unix.Write(fds[0], []byte("x")); err != unix.ENOSPC {
				t.Errorf("writing: %v, want the device's own answer", err)
			}
		}
		unix.Close(fds[0])
	}
	for _, name := range []string{"/dev/zero", "/proc/self/root/dev/full", "/proc/" + l.pid + "/root/dev/full", "/proc/self/cwd/full"} {
		errno, _, fds, _ := askOpener(t, c, l.secret, unix.O_RDONLY, name)
		if errno != unix.EACCES || len(fds) != 0 {
			t.Errorf("%s: %v, %d descriptors", name, errno, len(fds))
		}
	}
	waitDescriptors(t, l.pid, before)
}

// A pattern's device that is not there yet, appears, goes and comes again; and
// ioctl works on what is passed. Pseudo terminals stand for such devices.
func TestOpenerWithAPty(t *testing.T) {
	needDevice(t, "/dev/ptmx")
	// newPty makes the terminal whose name is slave, or the first one.
	var slave string
	newPty := func() int {
		t.Helper()
		m, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		n, err := unix.IoctlGetInt(m, unix.TIOCGPTN)
		if err == nil {
			err = unix.IoctlSetPointerInt(m, unix.TIOCSPTLCK, 0)
		}
		if err != nil {
			t.Fatal(err)
		}
		if name := "/dev/pts/" + strconv.Itoa(n); slave == "" {
			slave = name
		} else if name != slave {
			t.Skipf("another program took %s", slave)
		}
		return m
	}
	unix.Close(newPty()) // its number is free again

	before := openerProcesses(t)
	env, err := startOpener([]devPattern{mustPattern(t, slave, true)}, socketDir(t))
	if err != nil {
		t.Fatal(err)
	}
	sock, hexed, _ := strings.Cut(env, "#")
	var s secret
	if _, err := hex.Decode(s[:], []byte(hexed)); err != nil {
		t.Fatal(err)
	}
	c := dialOpener(t, sock)
	wantGone := func() {
		t.Helper()
		if errno, _, fds, _ := askOpener(t, c, s, unix.O_RDWR, slave); errno != unix.ENOENT || len(fds) != 0 {
			t.Errorf("not there: %v, %d descriptors", errno, len(fds))
		}
	}
	for range 2 {
		wantGone()
		master := newPty()
		errno, _, fds, _ := askOpener(t, c, s, unix.O_RDWR, slave)
		if errno != 0 || len(fds) != 1 {
			t.Fatalf("there: %v, %d descriptors", errno, len(fds))
		}
		if _, err := unix.IoctlGetTermios(fds[0], unix.TCGETS); err != nil {
			t.Error("ioctl on the passed descriptor:", err)
		}
		unix.Close(fds[0])
		unix.Close(master)
	}
	// Opening a terminal did not make it the opener's own.
	for pid := range openerProcesses(t) {
		if stat, err := os.ReadFile("/proc/" + pid + "/stat"); err == nil && !before[pid] {
			_, after, _ := strings.Cut(string(stat), ") ")
			if f := strings.Fields(string(after)); f[4] != "0" {
				t.Error("the opener has a terminal:", f[4])
			}
		}
	}
}
