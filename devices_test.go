package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// The table is shared with the programs that hand patterns to claustrum: they
// must accept and refuse the same strings with the same codes.
func TestParseDevPatternTable(t *testing.T) {
	raw, err := os.ReadFile("testdata/device-patterns.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Pattern string `json:"pattern"`
		OK      bool   `json:"ok"`
		Code    string `json:"code"`
		Part    string `json:"part"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) < 25 {
		t.Fatalf("only %d rows", len(rows))
	}
	for _, r := range rows {
		_, err := parseDevPattern(r.Pattern, false)
		var pe *patternError
		switch {
		case r.OK && err != nil:
			t.Errorf("%q: refused: %v", r.Pattern, err)
		case !r.OK && !errors.As(err, &pe):
			t.Errorf("%q: accepted, want %s", r.Pattern, r.Code)
		case !r.OK && (pe.code != r.Code || pe.part != r.Part):
			t.Errorf("%q: got %s %q, want %s %q", r.Pattern, pe.code, pe.part, r.Code, r.Part)
		}
	}
}

func mustPattern(t *testing.T, s string, write bool) devPattern {
	t.Helper()
	p, err := parseDevPattern(s, write)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDevPatternMatches(t *testing.T) {
	for _, c := range []struct {
		pattern, path string
		want          bool
	}{
		{"/dev/video*", "/dev/video10", true},
		{"/dev/video*", "/dev/video", true},
		{"/dev/video*", "/dev/video1/x", false},
		{"/dev/video*", "/dev/xvideo1", false},
		{"/dev/video*", "/dev/snd/video1", false},
		{"/dev/ttyACM?", "/dev/ttyACM0", true},
		{"/dev/ttyACM?", "/dev/ttyACM", false},
		{"/dev/ttyACM?", "/dev/ttyACM10", false},
		{"/dev/x?", "/dev/x\u00e9", true},
		{"/dev/snd/pcm*", "/dev/snd/pcmC0D0p", true},
		{"/dev/*video", "/dev/.video", true},
		{"/dev/a*b*c", "/dev/aXbYbZc", true},
		{"/dev/a*b*c", "/dev/aXcYb", false},
		{`/dev/a\b*`, `/dev/a\bc`, true},
		{`/dev/a\b*`, "/dev/abc", false},
		{"/dev/video0", "/dev/video0", true},
		{"/dev/video0", "/dev/video00", false},
		{"/dev/.*", "/dev/..", false},
		{"/dev/video*", "/dev//video1", false},
		{"/dev/video*", "dev/video1", false},
		{"/dev/video*", "/dev/snd/../video1", false},
	} {
		if got := mustPattern(t, c.pattern, false).matches(c.path); got != c.want {
			t.Errorf("%q matches %q = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
}

func TestAllowedBy(t *testing.T) {
	ro := []devPattern{mustPattern(t, "/dev/video*", false)}
	rw := []devPattern{mustPattern(t, "/dev/video*", true)}
	both := []devPattern{ro[0], mustPattern(t, "/dev/video1", true)}
	for _, c := range []struct {
		ps    []devPattern
		path  string
		flags uint32
		want  bool
	}{
		{ro, "/dev/video0", unix.O_RDONLY, true},
		{ro, "/dev/video0", unix.O_RDONLY | unix.O_NONBLOCK, true},
		{ro, "/dev/video0", unix.O_WRONLY, false},
		{ro, "/dev/video0", unix.O_RDWR, false},
		{ro, "/dev/video0", unix.O_ACCMODE, false},
		{ro, "/dev/video0", unix.O_RDONLY | unix.O_TRUNC, false},
		{rw, "/dev/video0", unix.O_RDWR | unix.O_TRUNC, true},
		{rw, "/dev/ttyS0", unix.O_RDONLY, false},
		{both, "/dev/video1", unix.O_RDWR, true},
		{both, "/dev/video0", unix.O_RDWR, false},
		{nil, "/dev/video0", unix.O_RDONLY, false},
	} {
		if got := allowedBy(c.ps, c.path, c.flags); got != c.want {
			t.Errorf("allowedBy(%v, %q, %#o) = %v, want %v", c.ps, c.path, c.flags, got, c.want)
		}
	}
}

func TestRequestThereAndBack(t *testing.T) {
	s := secret{1, 2, 3, 15: 16}
	for _, c := range []struct {
		flags uint32
		path  string
	}{
		{unix.O_RDWR | unix.O_NONBLOCK, "/dev/video0"},
		{flagsWhich, ""},
	} {
		b := encodeRequest(s, c.flags, c.path)
		if len(b) != 20+len(c.path) {
			t.Fatalf("length %d", len(b))
		}
		gs, gf, gp, err := decodeRequest(b)
		if err != nil || gs != s || gf != c.flags || gp != c.path {
			t.Errorf("got %v %#x %q %v", gs, gf, gp, err)
		}
	}
	if b := encodeRequest(s, 0x01020304, "/x"); !slices.Equal(b[16:], []byte{4, 3, 2, 1, '/', 'x'}) {
		t.Errorf("flags are not little-endian: %v", b[16:])
	}
}

func TestDecodeRequestRefuses(t *testing.T) {
	var s secret
	for name, b := range map[string][]byte{
		"nothing":            nil,
		"3 bytes":            {1, 2, 3},
		"19 bytes":           make([]byte, 19),
		"no path":            encodeRequest(s, 0, ""),
		"NUL in the path":    encodeRequest(s, 0, "/dev/a\x00b"),
		"5000 bytes of path": encodeRequest(s, 0, "/"+strings.Repeat("a", 4999)),
		"which with a path":  encodeRequest(s, flagsWhich, "/dev/x"),
	} {
		if _, _, _, err := decodeRequest(b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// runCapture calls run and returns its exit code and what it wrote to stderr.
// Only for arguments that run refuses or answers before confining anything.
func runCapture(t *testing.T, args ...string) (int, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	out := make(chan string)
	go func() { b, _ := io.ReadAll(r); out <- string(b) }()
	code := run(args)
	os.Stderr = old
	w.Close()
	return code, <-out
}

func TestDeviceFlagErrors(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"--rw-dev", "/dev/*", "--dev-dir", dir}, `--rw-dev "/dev/*"`},
		{[]string{"--ro-dev", "/data/x*", "--dev-dir", dir}, `--ro-dev "/data/x*"`},
		{[]string{"--ro-dev", "", "--dev-dir", dir}, `--ro-dev ""`},
		{[]string{"--ro-dev", "/dev/video*"}, "need --dev-dir"},
		{[]string{"--ro-dev", "/dev/video*", "--dev-dir", ""}, "need --dev-dir"},
		{[]string{"--ro-dev", "/dev/video*", "--dev-dir", filepath.Join(dir, "none")}, "--dev-dir"},
		{[]string{"--ro-dev", "/dev/video*", "--dev-dir", file}, "not a folder"},
		{[]string{"--no-fs", "--scope-signals", "--ro-dev", "/dev/video*", "--dev-dir", dir}, "--no-fs"},
		{[]string{"--no-fs", "--rw-dev", "/dev/video*", "--dev-dir", dir}, "--ro-dev, --rw-dev and --dev-dir cannot"},
		{[]string{"--no-fs", "--scope-signals", "--dev-dir", dir}, "--ro-dev, --rw-dev and --dev-dir cannot"},
	}
	if os.Getuid() != 0 {
		cases = append(cases,
			struct {
				args []string
				want string
			}{[]string{"--ro-dev", "/dev/video*", "--dev-dir", locked}, "not writable"},
			struct {
				args []string
				want string
			}{[]string{"--ro-dev", "/dev/video*", "--dev-dir", "/"}, "not your own"})
	}
	for _, c := range cases {
		code, stderr := runCapture(t, append(c.args, "--", "/bin/true")...)
		if code != exitUsage || !strings.Contains(stderr, c.want) {
			t.Errorf("%q: exit %d, stderr %q; want exit %d and %q", c.args, code, stderr, exitUsage, c.want)
		}
	}
}

// With valid flags CMD runs; all that may be said is that the devices are not
// available.
func TestDeviceFlagsRunTheCommand(t *testing.T) {
	requireLandlock(t)
	bin := buildBinary(t)
	var stdout, stderr strings.Builder
	cmd := exec.Command(bin, "--rox", "/usr", "--rox", "/bin", "--rox", "/lib", "--rox", "/lib64",
		"--best-effort", "--ro-dev", "/dev/video*", "--rw-dev", "/dev/ttyACM?",
		"--dev-dir", t.TempDir(), "--", "/bin/echo", "ran")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil || stdout.String() != "ran\n" {
		t.Fatalf("err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
	for _, line := range strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n") {
		if line != "" && !strings.HasPrefix(line, "claustrum: devices unavailable: ") {
			t.Errorf("unexpected line on stderr: %q", line)
		}
	}
}

// Every private first argument goes to its own function, before any flag is
// read, with the arguments that follow it.
func TestPrivateFirstArguments(t *testing.T) {
	names := []string{"claustrum-opener", "claustrum-supervisor", "claustrum-program", "with-devices", "probe-devices"}
	if len(privateCommands) != len(names) {
		t.Fatalf("%d private commands, want %d", len(privateCommands), len(names))
	}
	for _, name := range names {
		old, ok := privateCommands[name]
		if !ok {
			t.Errorf("%s is not dispatched", name)
			continue
		}
		var got []string
		privateCommands[name] = func(args []string) int { got = args; return 41 }
		code := run([]string{name, "--", "--no-such-flag"})
		privateCommands[name] = old
		if code != 41 || !slices.Equal(got, []string{"--", "--no-such-flag"}) {
			t.Errorf("%s: exit %d, args %q", name, code, got)
		}
	}
}
