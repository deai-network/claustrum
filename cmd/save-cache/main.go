// Command save-cache keeps the contents of saved files, encrypted, in a cache
// folder of the account, and writes a save's archive from them.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

// version is set via -ldflags at build time.
var version = "dev"

var errNotBuilt = errors.New("not built yet")

const (
	exitDone    = 0
	exitUsage   = 2
	exitNoCache = 3 // no cache possible here
	exitGivenUp = 4
)

// failure is why the program ends with exit 3 or 4; it is told as the last
// line. Text names no path below the cache's folder and nothing of the key.
type failure struct {
	Code string `json:"code"`
	Text string `json:"text"`
	exit int
}

func (f *failure) Error() string { return f.Code + ": " + f.Text }

func noCache(code, text string) *failure { return &failure{code, text, exitNoCache} }
func gaveUp(code, text string) *failure  { return &failure{code, text, exitGivenUp} }

// ioFailed is the failure "io" for what the system refused, without the path
// that Go's errors carry.
func ioFailed(what string, err error) *failure {
	var (
		p     *fs.PathError
		l     *os.LinkError
		errno syscall.Errno
	)
	switch {
	case errors.As(err, &p):
		err = p.Err
	case errors.As(err, &l):
		err = l.Err
	}
	if errors.As(err, &errno) {
		what += ": " + errno.Error()
	}
	return gaveUp("io", what)
}

// run is one run of a command.
type run struct {
	cmd    string
	cache  string // --cache
	door   string // --door
	folder string // --folder
	in     *engine
	out    *lines // "lay": descriptor 4; else standard output
	stdout io.Writer
}

// storeFor is the store of a "lay" or a "fill"; tests put a memStore here.
var storeFor = func(r *run, h Head, alive func()) (Store, error) {
	if r.door != "" {
		return dialDoor(r.door, h.Token)
	}
	return openStore(r.cache, h, alive)
}

// commands is what each takes; run is called with the head (none for "delete").
var commands = map[string]struct {
	cache, door, folder bool // the flags it may have
	run                 func(*run, Head) error
}{
	"lay":    {true, true, false, runLay},
	"fill":   {true, true, true, runFill},
	"keep":   {true, true, false, runKeep},
	"trim":   {true, false, false, runTrim},
	"delete": {true, false, false, runDelete},
}

// parseArgs gives the run that args ask for; false: wrong use.
func parseArgs(args []string, stderr io.Writer) (*run, bool) {
	wrong := func(text string) (*run, bool) {
		fmt.Fprintln(stderr, "save-cache: "+text)
		return nil, false
	}
	if len(args) == 0 {
		return wrong("no command")
	}
	c, ok := commands[args[0]]
	if !ok {
		return wrong("unknown command")
	}
	r := &run{cmd: args[0]}
	f := flag.NewFlagSet(r.cmd, flag.ContinueOnError)
	f.SetOutput(stderr)
	if c.cache {
		f.StringVar(&r.cache, "cache", "", "the cache's folder")
	}
	if c.door {
		f.StringVar(&r.door, "door", "", "the door's socket")
	}
	if c.folder {
		f.StringVar(&r.folder, "folder", "", "the folder to read")
	}
	if f.Parse(args[1:]) != nil {
		return nil, false
	}
	switch {
	case f.NArg() > 0:
		return wrong("too many arguments")
	case r.cmd == "keep" && (r.cache == "" || r.door == ""):
		return wrong("keep needs --cache and --door")
	case (r.cmd == "lay" || r.cmd == "fill") && (r.cache == "") == (r.door == ""):
		return wrong("either --cache or --door")
	case c.folder && r.folder == "":
		return wrong("fill needs --folder")
	case (r.door == "" || r.cmd == "keep") && !isCacheDir(r.cache):
		// so that "delete" can never remove anything else
		return wrong("--cache must be a folder optio-save-cache/<32 hex>, as a full and clean path")
	}
	return r, true
}

func isCacheDir(dir string) bool {
	return filepath.IsAbs(dir) && filepath.Clean(dir) == dir && isHex32(filepath.Base(dir)) &&
		filepath.Base(filepath.Dir(dir)) == "optio-save-cache"
}

// runProgram is the whole program but the process's own settings. back is
// descriptor 4, nil when it isn't open.
func runProgram(args []string, stdin io.Reader, stdout, back, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "--version" {
		fmt.Fprintln(stdout, "save-cache "+version)
		return exitDone
	}
	r, ok := parseArgs(args, stderr)
	if !ok {
		return exitUsage
	}
	r.stdout, r.in = stdout, newEngine(stdin)
	r.out = newLines(stdout)
	if r.cmd == "lay" {
		if back == nil {
			fmt.Fprintln(stderr, "save-cache: descriptor 4 is not open")
			return exitUsage
		}
		r.out = newLines(back)
	}
	var h Head
	var err error
	if r.cmd != "delete" {
		h, err = r.in.head(r.cmd, r.door != "" && r.cmd != "keep")
	}
	if err == nil {
		err = commands[r.cmd].run(r, h)
	}
	if err == nil {
		return exitDone
	}
	var f *failure
	if !errors.As(err, &f) {
		f = ioFailed("the command failed", err)
	}
	r.out.failed(f) // nobody is left to tell when this fails
	return f.exit
}

func runTrim(r *run, h Head) error {
	c, err := openCache(r.cache, h)
	if err != nil {
		return err
	}
	use, err := c.makeRoom(nobody)
	if err != nil {
		return err
	}
	return r.out.end(use)
}

func runDelete(r *run, _ Head) error {
	if err := deleteCache(r.cache); err != nil {
		return err
	}
	return r.out.end(struct{}{})
}

// inherited is descriptor fd when whoever started the program gave it: the
// program's own descriptors close on exec, a given one doesn't.
func inherited(fd uintptr) *os.File {
	flags, err := unix.FcntlInt(fd, unix.F_GETFD, 0)
	if err != nil || flags&unix.FD_CLOEXEC != 0 {
		return nil
	}
	return os.NewFile(fd, "back")
}

// settle sets what holds for the whole process: files of its own only, no core
// file and no look into its memory by others, at most 4 processors.
func settle() {
	unix.Umask(0o077)
	unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
	unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{})
	runtime.GOMAXPROCS(min(4, runtime.GOMAXPROCS(0)))
	// a reader that is gone is an error of the write, not the end of the process
	signal.Ignore(syscall.SIGPIPE)
}

func main() {
	var back io.Writer
	if f := inherited(4); f != nil {
		back = f
	}
	settle()
	os.Exit(runProgram(os.Args[1:], os.Stdin, os.Stdout, back, os.Stderr))
}
