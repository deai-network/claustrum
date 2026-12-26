package main

// Device name patterns, and the messages between the program that asks for a
// device and the opener that decides.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	// envDevices tells a program where the opener is: <socket>#<secret in hex>.
	envDevices = "CLAUSTRUM_DEVICES"
	// envSelf is claustrum's own real path.
	envSelf = "CLAUSTRUM_SELF"

	// maxDevPath is the longest pattern, and the longest path in a request.
	maxDevPath = 4096
	// requestHeader is the secret and the flags; maxRequest a whole request.
	requestHeader = 16 + 4
	maxRequest    = requestHeader + maxDevPath
	// flagsWhich, with no path, asks which patterns there are.
	flagsWhich uint32 = 0xffffffff
)

// devPattern is a device name pattern: a folder below /dev (or /dev itself) and
// a name in it that may hold the wildcards * and ?.
type devPattern struct {
	dir, name string
	write     bool
}

// patternError says why a pattern is refused. code is the same as the one other
// programs use for the same rule; part is the piece of the pattern at fault.
type patternError struct{ code, part string }

var patternTexts = map[string]string{
	"empty":              "the pattern is empty",
	"not-absolute":       "the pattern is not an absolute path",
	"not-in-dev":         "the pattern is not below /dev/",
	"control-character":  "the pattern holds a control character",
	"too-long":           "the pattern is longer than 4096 bytes",
	"bad-part":           `the pattern has a part that is empty, "." or "..", or holds "~" or "["`,
	"wildcard-in-folder": "wildcards are allowed in the last part only",
	"double-star":        "two * may not stand side by side",
	"only-wildcards":     "the last part needs a character that is not a wildcard",
}

func (e *patternError) Error() string {
	if e.part != "" {
		return fmt.Sprintf("%s: %q", patternTexts[e.code], e.part)
	}
	return patternTexts[e.code]
}

// parseDevPattern checks s; the order of the rules decides which one is named.
// testdata/device-patterns.json holds the cases.
func parseDevPattern(s string, write bool) (devPattern, error) {
	refuse := func(code, part string) (devPattern, error) {
		return devPattern{}, &patternError{code, part}
	}
	switch {
	case s == "":
		return refuse("empty", "")
	case s[0] != '/':
		return refuse("not-absolute", "")
	case !strings.HasPrefix(s, "/dev/"):
		return refuse("not-in-dev", "")
	case strings.IndexFunc(s, unicode.IsControl) >= 0:
		return refuse("control-character", "")
	case len(s) > maxDevPath:
		return refuse("too-long", "")
	}
	parts := strings.Split(s[1:], "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." || strings.ContainsAny(p, "~[") {
			return refuse("bad-part", p)
		}
	}
	name := parts[len(parts)-1]
	for _, p := range parts[:len(parts)-1] {
		if strings.ContainsAny(p, "*?") {
			return refuse("wildcard-in-folder", p)
		}
	}
	if strings.Contains(name, "**") {
		return refuse("double-star", "")
	}
	if strings.Trim(name, "*?") == "" {
		return refuse("only-wildcards", name)
	}
	return devPattern{dir: s[:len(s)-len(name)-1], name: name, write: write}, nil
}

// matches reports whether the clean absolute path p names lies in the pattern's
// own folder under a matching name.
func (p devPattern) matches(name string) bool {
	if !path.IsAbs(name) || path.Clean(name) != name {
		return false
	}
	i := strings.LastIndexByte(name, '/')
	return name[:i] == p.dir && matchName(p.name, name[i+1:])
}

// matchName matches a name without "/": * stands for any run of characters, ?
// for one; every other character, a backslash too, stands for itself.
func matchName(pattern, name string) bool {
	p, n := 0, 0
	star, resume := -1, 0 // the last * and where its run may grow from
	for n < len(name) {
		switch {
		case p < len(pattern) && pattern[p] == '*':
			star, resume = p, n
			p++
		case p < len(pattern) && pattern[p] == '?':
			_, size := utf8.DecodeRuneInString(name[n:])
			p, n = p+1, n+size
		case p < len(pattern) && pattern[p] == name[n]:
			p, n = p+1, n+1
		case star >= 0:
			resume++
			p, n = star+1, resume
		default:
			return false
		}
	}
	return strings.Trim(pattern[p:], "*") == ""
}

// allowedBy reports whether some pattern matches path and allows the access that
// the open flags ask for.
func allowedBy(ps []devPattern, path string, flags uint32) bool {
	writes := flags&unix.O_ACCMODE != unix.O_RDONLY || flags&unix.O_TRUNC != 0
	for _, p := range ps {
		if (p.write || !writes) && p.matches(path) {
			return true
		}
	}
	return false
}

// secret tells the programs of one launch from others of the same account.
type secret [16]byte

// A request is the secret, the open flags (little-endian) and the path's bytes.
func encodeRequest(s secret, flags uint32, path string) []byte {
	b := append(make([]byte, 0, requestHeader+len(path)), s[:]...)
	b = binary.LittleEndian.AppendUint32(b, flags)
	return append(b, path...)
}

// decodeRequest takes a request apart. s and flags are set whenever b is long
// enough to hold them, also with an error.
func decodeRequest(b []byte) (s secret, flags uint32, path string, err error) {
	if len(b) < requestHeader {
		return s, 0, "", errors.New("request too short")
	}
	copy(s[:], b)
	flags = binary.LittleEndian.Uint32(b[len(s):])
	path = string(b[requestHeader:])
	switch {
	case len(b) > maxRequest:
		err = errors.New("request too long")
	case strings.IndexByte(path, 0) >= 0:
		err = errors.New("NUL in the path")
	case flags == flagsWhich && path != "":
		err = errors.New("a path where none belongs")
	case flags != flagsWhich && path == "":
		err = errors.New("no path")
	}
	if err != nil {
		path = ""
	}
	return s, flags, path, err
}

// deviceOptions are the values of --ro-dev, --rw-dev and --dev-dir.
type deviceOptions struct {
	ro, rw stringSlice
	dir    string
}

func (o deviceOptions) given() bool { return len(o.ro)+len(o.rw) > 0 || o.dir != "" }

// check parses the patterns and, when there are any, returns the folder of
// --dev-dir as an absolute path.
func (o deviceOptions) check() (ps []devPattern, dir string, err error) {
	for _, list := range []struct {
		flag     string
		patterns []string
		write    bool
	}{{"--ro-dev", o.ro, false}, {"--rw-dev", o.rw, true}} {
		for _, s := range list.patterns {
			p, err := parseDevPattern(s, list.write)
			if err != nil {
				return nil, "", fmt.Errorf("%s %q: %w", list.flag, s, err)
			}
			ps = append(ps, p)
		}
	}
	if len(ps) == 0 {
		return nil, "", nil
	}
	if o.dir == "" {
		return nil, "", errors.New("--ro-dev and --rw-dev need --dev-dir")
	}
	if dir, err = filepath.Abs(o.dir); err != nil {
		return nil, "", fmt.Errorf("--dev-dir: %w", err)
	}
	info, err := os.Stat(dir)
	switch {
	case err != nil:
		return nil, "", fmt.Errorf("--dev-dir: %w", err)
	case !info.IsDir():
		return nil, "", fmt.Errorf("--dev-dir %s: not a folder", dir)
	case int(info.Sys().(*syscall.Stat_t).Uid) != os.Getuid():
		return nil, "", fmt.Errorf("--dev-dir %s: not your own folder", dir)
	case unix.Access(dir, unix.W_OK|unix.X_OK) != nil:
		return nil, "", fmt.Errorf("--dev-dir %s: not writable", dir)
	}
	return ps, dir, nil
}
