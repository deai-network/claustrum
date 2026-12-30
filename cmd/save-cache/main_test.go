package main

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestVersion(t *testing.T) {
	code, out, _ := runCmd(strings.NewReader(""), "--version")
	if code != 0 || out != "save-cache dev\n" {
		t.Fatalf("%d %q", code, out)
	}
}

func TestOnlyACacheFolderIsTaken(t *testing.T) {
	hex32 := testCache
	for _, dir := range []string{
		"", "/", "/tmp/x", "/x/optio-save-cache", "/x/optio-save-cache/abc", "/x/other/" + hex32,
		"/x/optio-save-cache/" + hex32 + "0", "/x/optio-save-cache/" + strings.ToUpper(hex32),
		"/x/optio-save-cache/" + hex32 + "/", "/x/optio-save-cache/" + hex32 + "/..",
		"/x/../optio-save-cache/" + hex32, "optio-save-cache/" + hex32,
	} {
		for _, args := range [][]string{
			{"delete", "--cache", dir}, {"trim", "--cache", dir}, {"lay", "--cache", dir},
			{"fill", "--cache", dir, "--folder", "/x"}, {"keep", "--cache", dir, "--door", "/x/door"},
		} {
			if code, out, back := runCmd(strings.NewReader(""), args...); code != exitUsage || out+back != "" {
				t.Errorf("%q: exit %d %q %q", args, code, out, back)
			}
		}
	}
}

func TestWrongUseIsExitTwo(t *testing.T) {
	dir := testCacheDir(t)
	for _, args := range [][]string{
		{}, {"nothing"}, {"--version", "x"}, {"lay"}, {"lay", "--cache", dir, "--door", "/d"},
		{"lay", "--cache", dir, "--folder", "/x"}, {"fill", "--cache", dir}, {"fill", "--folder", "/x"},
		{"keep", "--cache", dir}, {"keep", "--door", "/d"}, {"trim"}, {"trim", "--door", "/d"},
		{"delete", "--cache", dir, "more"}, {"trim", "--cache", dir, "--nothing"},
	} {
		if code, _, _ := runCmd(strings.NewReader(""), args...); code != exitUsage {
			t.Errorf("%q: exit %d", args, code)
		}
	}
	// "lay" without its way back
	if code := runProgram([]string{"lay", "--cache", dir}, strings.NewReader(""), os.Stderr, nil, os.Stderr); code != exitUsage {
		t.Error("lay without descriptor 4:", code)
	}
}

// A head that doesn't come is told as the last line, on descriptor 4 for "lay"
// and on standard output for the others.
func TestFailuresAreTheLastLine(t *testing.T) {
	useStore(t, newMemStore())
	dir := testCacheDir(t)
	code, out, back := runCmd(strings.NewReader(""), "lay", "--cache", dir)
	if code != exitGivenUp || out != "" || !strings.Contains(back, `{"failed":{"code":"bad-input"`) {
		t.Errorf("lay: %d %q %q", code, out, back)
	}
	code, out, back = runCmd(strings.NewReader(""), "fill", "--cache", dir, "--folder", "/x")
	if code != exitGivenUp || back != "" || !strings.Contains(out, `"code":"bad-input"`) {
		t.Errorf("fill: %d %q %q", code, out, back)
	}
}

// What a command returns is the last line and the exit code: 3 when no cache
// is possible here, 4 when the program gave up.
func TestExitCodeIsTheFailures(t *testing.T) {
	old := commands["trim"]
	t.Cleanup(func() { commands["trim"] = old })
	for _, c := range []struct {
		err  error
		code int
		line string
	}{
		{errBusy, 3, `{"failed":{"code":"busy",`},
		{noCache("not-ours", "x"), 3, `{"failed":{"code":"not-ours",`},
		{gaveUp("damaged", "x"), 4, `{"failed":{"code":"damaged",`},
		{errors.New("anything else"), 4, `{"failed":{"code":"io",`},
	} {
		changed := old
		changed.run = func(*run, Head) error { return c.err }
		commands["trim"] = changed
		code, out, _ := runCmd(&newInput().head(map[string]any{"v": 1}).Buffer, "trim", "--cache", testCacheDir(t))
		if code != c.code || !strings.HasPrefix(out, c.line) {
			t.Errorf("%v: exit %d, %q", c.err, code, out)
		}
	}
}

// The real process, held at its head: files of its own only, no core file, no
// look into it by others, and a reader that is gone doesn't end it. The child
// is this test binary, which takes all that away before it becomes the program.
func TestProcessIsSettled(t *testing.T) {
	if dir := os.Getenv("SAVE_CACHE_TEST_PROGRAM"); dir != "" {
		unix.Umask(0)
		var core unix.Rlimit
		unix.Getrlimit(unix.RLIMIT_CORE, &core)
		core.Cur = core.Max
		unix.Setrlimit(unix.RLIMIT_CORE, &core)
		os.Args = []string{"save-cache", "trim", "--cache", dir}
		main()
	}
	child := exec.Command(os.Args[0], "-test.run=^TestProcessIsSettled$")
	child.Env = append(os.Environ(), "SAVE_CACHE_TEST_PROGRAM="+testCacheDir(t))
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Wait()
	defer stdin.Close()
	of := func(file string) (string, error) {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/%s", child.Process.Pid, file))
		return string(b), err
	}
	var wrong []string
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		wrong = nil
		status, _ := of("status")
		if !strings.Contains(status, "Umask:\t0077\n") {
			wrong = append(wrong, "umask is not 077")
		}
		_, after, _ := strings.Cut(status, "SigIgn:\t")
		ignored, _, _ := strings.Cut(after, "\n")
		if mask, _ := strconv.ParseUint(ignored, 16, 64); mask&(1<<(syscall.SIGPIPE-1)) == 0 {
			wrong = append(wrong, "SIGPIPE ends it")
		}
		limits, _ := of("limits")
		_, after, _ = strings.Cut(limits, "Max core file size")
		if f := strings.Fields(after); len(f) < 2 || f[0] != "0" || f[1] != "0" {
			wrong = append(wrong, "a core file may be written")
		}
		// root reads it all the same
		if _, err := of("environ"); os.Geteuid() != 0 && !errors.Is(err, fs.ErrPermission) {
			wrong = append(wrong, "others may look into it")
		}
		if wrong == nil {
			return
		}
		if time.Now().After(end) {
			t.Fatal(strings.Join(wrong, ", "))
		}
	}
}

func TestIOFailuresNameNoPath(t *testing.T) {
	path := "/x/optio-save-cache/" + testCache + "/lock"
	for _, err := range []error{
		&fs.PathError{Op: "open", Path: path, Err: syscall.EACCES},
		&os.LinkError{Op: "rename", Old: path, New: path, Err: syscall.EACCES},
		errors.New("open " + path),
	} {
		f := ioFailed("cannot open the lock", err)
		if f.Code != "io" || f.exit != exitGivenUp || !strings.HasPrefix(f.Text, "cannot open the lock") || strings.Contains(f.Text, "/") {
			t.Errorf("%+v", f)
		}
	}
	if f := ioFailed("cannot open", &fs.PathError{Path: path, Err: syscall.EACCES}); f.Text != "cannot open: permission denied" {
		t.Errorf("%q", f.Text)
	}
}

func TestKeyIsInNoErrorText(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(testKey)
	secrets := []string{string(testKey), key, key[:12], hex.EncodeToString(testKey)[:16], "0123456789ab"}
	check := func(what, s string) {
		for _, secret := range secrets {
			if strings.Contains(s, secret) {
				t.Errorf("%s: %q", what, s)
			}
		}
	}
	head := `{"v":1,"agent":"` + testAgent + `","size":1,"key":"` + key + `"`
	for _, h := range []string{
		head, head + `,}`, head + `,"limit":"x"}`, `{"key":` + key + `}`, `{"key":"!` + key + `"}`,
		`{"v":1,"agent":"` + testAgent + `","size":1,"key":"` + key + key + `"}`,
		`{"v":1,"agent":"x","size":1,"key":"` + key + `"}`, head + `}`,
	} {
		in := newInput().frame(frameHead, []byte(h))
		for _, cmd := range []string{"fill", "trim"} {
			args := []string{cmd, "--cache", testCacheDir(t)}
			if cmd == "fill" {
				args = append(args, "--folder", "/x")
			}
			var out, errs strings.Builder
			copy := *in
			runProgram(args, &copy.Buffer, &out, &out, &errs)
			check(cmd, out.String()+errs.String())
		}
	}
	if _, err := seal(testKey[:31], testSealContext, nil); err != nil {
		check("seal", err.Error())
	}
	if _, err := open(testKey, testSealContext, testKey); err != nil {
		check("open", err.Error())
	}
}
