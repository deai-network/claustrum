package main

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"testing"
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

// Each command reaches its own function with the head, and what it returns is
// the last line and the exit code.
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
