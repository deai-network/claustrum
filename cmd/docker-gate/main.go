// Command docker-gate stands between a task's agent and Docker's socket, so that
// the task's containers count to the task's memory budget.
//
// Every command prints exactly one line of JSON on standard output. Exit 0 goes
// with {"ok":true,...}, exit 1 with {"ok":false,"error":"<code>","text":"..."},
// exit 2 with the same shape for wrong usage (code "usage"), and exit 3 too for
// a "list" that can't ask Docker.
//
// A gate either has a budget for the task's memory, or with --count-only it has
// none: it labels what the task makes and refuses nothing for memory.
//
// With --map or --same the agent sees other paths than Docker, and what is to be
// mounted is resolved as the agent sees it (paths.go); --hide names what it
// doesn't see of them.
//
// "serve" is the running gate; only "start" runs it (see serveArgs).
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// version is set via -ldflags at build time.
var version = "dev"

const (
	exitFailed = 1
	exitUsage  = 2
	exitUnseen = 3 // "list": Docker can't be asked
)

// What the commands call; tests replace them.
var commands = struct {
	start     func(StartOptions) (any, error)
	serve     func(StartOptions) error
	status    func(dir string, since int) (any, error)
	setBudget func(dir string, mb int, keepUse bool) (any, error)
	stop      func(record string) (any, error)
	list      func(record string) (any, error)
	end       func(record string, grace, limit time.Duration) (any, error)
}{Start, Serve, Status, SetBudget, Stop, List, End}

// Failure is an error with a code of its own and, if need be, more fields for
// the answer line (set-budget: "containersMb"). A *Refusal is answered by its
// code too; any other error gets the code "failed".
type Failure struct {
	Code, Text string
	Extra      map[string]any
	Exit       int // 0: exitFailed
}

func (f *Failure) Error() string { return f.Text }

// noBudget is the code of a set-budget sent to a gate that only counts.
const noBudget = "no-budget"

// The values of the commands' answers. Lists must not be nil: they are written
// as [] and not as null.
type StartAnswer struct {
	Socket string   `json:"socket"`
	Ended  []string `json:"ended"`
	// running containers of the task that have the socket mounted and see the
	// old one until they are restarted
	Remount []string `json:"remount"`
	// the task's image builder and buildx's folder for it; without one, neither
	Builder      string `json:"builder,omitempty"`
	BuildxConfig string `json:"buildxConfig,omitempty"`
}

type StatusAnswer struct {
	BudgetMB   *int            `json:"budgetMb"` // nil: the gate only counts
	AgentMB    *int            `json:"agentMb"`
	Containers []ContainerLine `json:"containers"`
	Notices    []Note          `json:"notices"`
}

type ContainerLine struct {
	Name  string `json:"name"`
	MB    int    `json:"mb"`
	State string `json:"state"`
}

type SetBudgetAnswer struct {
	AgentMB int `json:"agentMb"`
}

// StopAnswer names the image builder that "stop" removed, and what of it is left.
type StopAnswer struct {
	Ended []string `json:"ended"`
	Left  []string `json:"left"`
}

type ListAnswer struct {
	Containers []ListedContainer `json:"containers"`
}

// ListedContainer is one of the task's containers. StartedAt is null for one
// that never started, MemoryMB (what it uses now) for one that doesn't run or
// whose use can't be told, LimitMB for one without a limit.
type ListedContainer struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Image     string  `json:"image"`
	State     string  `json:"state"`
	StartedAt *string `json:"startedAt"`
	MemoryMB  *int    `json:"memoryMb"`
	LimitMB   *int    `json:"limitMb"`
}

type EndAnswer struct {
	Ended []string `json:"ended"`
	Left  []string `json:"left"`
}

// answerLine is the one line, newline included, that says how a command went.
// The control socket answers with the same line.
func answerLine(v any, err error) []byte {
	head := `{"ok":true`
	if err != nil {
		code, extra := "failed", map[string]any(nil)
		var f *Failure
		var r *Refusal
		if errors.As(err, &f) {
			code, extra = f.Code, f.Extra
		} else if errors.As(err, &r) {
			code = r.Code
		}
		c, _ := json.Marshal(code)
		t, _ := json.Marshal(err.Error())
		head = `{"ok":false,"error":` + string(c) + `,"text":` + string(t)
		v = extra
	}
	body := []byte("{}")
	if v != nil {
		b, merr := json.Marshal(v)
		if merr != nil || (len(b) < 2 || b[0] != '{') && string(b) != "null" {
			return answerLine(nil, fmt.Errorf("an answer that is no JSON object: %v %s", merr, b))
		}
		if string(b) != "null" {
			body = b
		}
	}
	if len(body) > 2 {
		head += ","
	}
	return append(append([]byte(head), body[1:]...), '\n')
}

// serveArgs are the words with which "start" runs "serve", after the program.
func serveArgs(o StartOptions) []string {
	a := []string{"serve", "--record", o.Record, "--dir", o.Dir, "--label", o.Label,
		"--upstream", o.Upstream}
	if o.CountOnly {
		a = append(a, "--count-only")
	} else {
		a = append(a, "--budget-mb", strconv.Itoa(o.BudgetMB), "--builds", o.Builds,
			"--limit-cmd", o.LimitCmd, "--usage-cmd", o.UsageCmd)
	}
	if o.Keep {
		a = append(a, "--keep")
	}
	for _, m := range o.Maps {
		a = append(a, "--map", m.View+"="+m.Host)
	}
	for _, s := range o.Same {
		a = append(a, "--same", s)
	}
	for _, h := range o.Hide {
		a = append(a, "--hide", h)
	}
	if o.BuildxKeepDir {
		a = append(a, "--buildx-keep-dir")
	}
	if o.IdleEvery > 0 {
		a = append(a, "--idle-every", o.IdleEvery.String())
	}
	return a
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout))
}

type usageError string

func (u usageError) Error() string { return string(u) }

func run(argv []string, out io.Writer) int {
	if len(argv) == 1 && argv[0] == "--version" {
		fmt.Fprintf(out, "docker-gate %s\n", version)
		return 0
	}
	v, err := command(argv)
	var u usageError
	if errors.As(err, &u) {
		out.Write(answerLine(nil, &Failure{Code: "usage", Text: u.Error()}))
		return exitUsage
	}
	out.Write(answerLine(v, err))
	if err != nil {
		var f *Failure
		if errors.As(err, &f) && f.Exit != 0 {
			return f.Exit
		}
		return exitFailed
	}
	return 0
}

// command parses the words and runs what they name.
func command(argv []string) (any, error) {
	if len(argv) == 0 {
		return nil, usageError("no command: start, status, set-budget, stop, list, end or --version")
	}
	name := argv[0]
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	// parse reads the flags; every one in required has to be given, and not empty.
	parse := func(required ...string) error {
		if err := fs.Parse(argv[1:]); err != nil {
			return usageError(name + ": " + err.Error())
		}
		if fs.NArg() > 0 {
			return usageError(name + ": unexpected " + strconv.Quote(fs.Arg(0)))
		}
		given := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { given[f.Name] = f.Value.String() != "" })
		for _, r := range required {
			if !given[r] {
				return usageError(name + ": --" + r + " is needed")
			}
		}
		return nil
	}

	switch name {
	case "start", "serve":
		var o StartOptions
		fs.StringVar(&o.Record, "record", "", "")
		fs.StringVar(&o.Dir, "dir", "", "")
		fs.StringVar(&o.Label, "label", "", "")
		fs.StringVar(&o.Upstream, "upstream", "", "")
		fs.IntVar(&o.BudgetMB, "budget-mb", 0, "")
		fs.StringVar(&o.Builds, "builds", "", "")
		fs.StringVar(&o.LimitCmd, "limit-cmd", "", "")
		fs.StringVar(&o.UsageCmd, "usage-cmd", "", "")
		fs.BoolVar(&o.Keep, "keep", false, "")
		fs.DurationVar(&o.IdleEvery, "idle-every", 0, "") // for tests
		fs.BoolVar(&o.CountOnly, "count-only", false, "")
		fs.Func("map", "", func(v string) error {
			view, host, ok := strings.Cut(v, "=")
			if !ok || !cleanAbs(view) || !cleanAbs(host) {
				return errors.New("VIEW=HOST, two absolute paths in their plain form")
			}
			o.Maps = append(o.Maps, Mapping{view, host})
			return nil
		})
		fs.Func("same", "", func(v string) error {
			if !cleanAbs(v) {
				return errors.New("an absolute path in its plain form")
			}
			o.Same = append(o.Same, v)
			return nil
		})
		fs.Func("hide", "", func(v string) error {
			if !cleanAbs(v) {
				return errors.New("an absolute path in its plain form")
			}
			o.Hide = append(o.Hide, v)
			return nil
		})
		fs.BoolVar(&o.BuildxKeepDir, "buildx-keep-dir", false, "")
		if err := parse("record", "dir", "label", "upstream"); err != nil {
			return nil, err
		}
		if len(o.Hide) > 0 && o.view() == nil {
			return nil, usageError(name + ": --hide goes with --map or --same")
		}
		given := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { given[f.Name] = f.Value.String() != "" })
		for _, b := range []string{"budget-mb", "builds", "limit-cmd", "usage-cmd"} {
			switch {
			case o.CountOnly && wasSet(fs, b):
				return nil, usageError(name + ": --" + b + " does not go with --count-only")
			case !o.CountOnly && !given[b]:
				return nil, usageError(name + ": --" + b + " is needed")
			}
		}
		if !o.CountOnly && o.BudgetMB <= 0 {
			return nil, usageError(name + ": --budget-mb must be above 0")
		}
		if !o.CountOnly && o.Builds != "refuse" && o.Builds != "count-not" {
			return nil, usageError(name + ": --builds is refuse or count-not")
		}
		if name == "serve" {
			return nil, commands.serve(o)
		}
		return commands.start(o)
	case "status":
		dir := fs.String("dir", "", "")
		since := fs.Int("since", 0, "")
		if err := parse("dir"); err != nil {
			return nil, err
		}
		if *since < 0 {
			return nil, usageError("status: --since must not be negative")
		}
		return commands.status(*dir, *since)
	case "set-budget":
		dir := fs.String("dir", "", "")
		mb := fs.Int("budget-mb", 0, "")
		keepUse := fs.Bool("keep-use", false, "")
		if err := parse("dir", "budget-mb"); err != nil {
			return nil, err
		}
		if *mb <= 0 {
			return nil, usageError("set-budget: --budget-mb must be above 0")
		}
		return commands.setBudget(*dir, *mb, *keepUse)
	case "stop", "list":
		record := fs.String("record", "", "")
		if err := parse("record"); err != nil {
			return nil, err
		}
		if name == "stop" {
			return commands.stop(*record)
		}
		return commands.list(*record)
	case "end":
		record := fs.String("record", "", "")
		grace := fs.Int("grace-s", 0, "")
		limit := fs.Int("limit-s", 0, "")
		if err := parse("record", "grace-s", "limit-s"); err != nil {
			return nil, err
		}
		if *grace < 0 || *limit <= 0 {
			return nil, usageError("end: --grace-s must be 0 or more, --limit-s above 0")
		}
		return commands.end(*record, time.Duration(*grace)*time.Second, time.Duration(*limit)*time.Second)
	}
	return nil, usageError("unknown command " + strconv.Quote(name) + ": start, status, set-budget, stop, list, end or --version")
}

func cleanAbs(p string) bool { return filepath.IsAbs(p) && filepath.Clean(p) == p }

// wasSet says whether the flag was among the words, with whatever value.
func wasSet(fs *flag.FlagSet, name string) (set bool) {
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}
