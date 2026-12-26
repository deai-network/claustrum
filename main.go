package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// version is set via -ldflags at build time.
var version = "dev"

// stringSlice is a repeatable string flag (e.g. --ro A --ro B).
type stringSlice []string

func (s *stringSlice) String() string { return fmt.Sprintf("%v", []string(*s)) }
func (s *stringSlice) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// privateCommands are the first arguments that are dispatched before any flag is
// read; each gets what follows it. To run a program of such a name, put it after
// "--".
var privateCommands = map[string]func(args []string) int{
	"claustrum-opener":     func([]string) int { return openerMain() },
	"claustrum-supervisor": func([]string) int { return supervisorMain() },
	"claustrum-program":    programMain,
	"with-devices":         withDevices,
	"probe-devices":        func([]string) int { return probeDevices() },
}

func usage(w *os.File) {
	fmt.Fprintf(w, `claustrum %s — run a command confined to a filesystem allowlist (Landlock).

Usage:
  claustrum [--ro P]... [--rox P]... [--rw P]... [--rwx P]... \
            [--best-effort] [--abi-min N] [--scope-signals[=MODE]]
            [--scope-unix[=MODE] [--unix P]...]
            [--deny-tcp PORT]... [--deny-tcp-mode=MODE]
            [--ro-dev PATTERN]... [--rw-dev PATTERN]... [--dev-dir DIR]
            -- CMD [ARGS...]
  claustrum --no-fs [--scope-signals[=MODE]] [--scope-unix[=MODE] [--unix P]...]
            [--deny-tcp PORT]... [--deny-tcp-mode=MODE] -- CMD [ARGS...]
  claustrum with-devices -- CMD [ARGS...]
  claustrum probe-devices

Grants (repeatable):
  --ro   PATH   read-only
  --rox  PATH   read + execute (system binaries/libraries)
  --rw   PATH   read + write
  --rwx  PATH   read + write + execute

Options:
  --best-effort   degrade on older kernels instead of failing
  --abi-min N     require Landlock ABI >= N, else exit %d without running CMD
  --scope-signals[=best-effort|strict]
                  also confine signals: CMD cannot signal processes outside its
                  Landlock domain (needs ABI 6, Linux 6.12+). A bare flag means
                  best-effort: on an older kernel print a note to stderr and run
                  CMD anyway. strict: exit %d without running CMD instead.
                  Independent of --best-effort, which governs path rules only.
                  The value needs "=" (--scope-signals=strict); a repeated flag
                  takes the strictest value.
  --scope-unix[=best-effort|strict]
                  also confine unix sockets: CMD cannot connect or send to a
                  server outside its Landlock domain. Path sockets need ABI 9
                  (Linux 7.1+), abstract sockets ABI 6 (6.12+); each missing
                  part is reported on its own line. best-effort goes on with
                  what the kernel has; strict needs both, else exit %d without
                  running CMD. Values and repeats as for --scope-signals.
  --unix PATH     a socket, or a folder of sockets, outside the sandbox that
                  stays reachable under --scope-unix (repeatable; path sockets
                  only). Ignored without --scope-unix, or if PATH is missing.
  --deny-tcp PORT
                  CMD cannot connect to this TCP port, on any address, IPv4 or
                  IPv6 (repeatable; needs ABI 4, Linux 6.7+). Also refused, for
                  every port: MPTCP and SMC sockets, TCP fast open, io_uring,
                  and 32-bit socketcall. Binding, other ports and UDP stay free.
  --deny-tcp-mode=best-effort|strict
                  best-effort (the default): on a kernel that cannot, print a
                  note to stderr and run CMD anyway. strict: exit %d without
                  running CMD instead. Needs --deny-tcp.
  --ro-dev PATTERN, --rw-dev PATTERN
                  devices that a program started with "claustrum with-devices"
                  may open, read-only or read and write, also ones that appear
                  later (repeatable). Character devices only. PATTERN lies below
                  /dev/; * and ? stand in its last part only. Needs --dev-dir.
  --dev-dir DIR   an existing, writable folder of your own for the socket of
                  the device patterns
  --no-fs         apply no path rules; needs --scope-signals, --scope-unix or
                  --deny-tcp, and no grants
  --version       print version and exit

Anything not granted is denied (EACCES). The network is not restricted, except
by --deny-tcp.
`, version, exitNoLandlock, exitNoLandlock, exitNoLandlock, exitNoLandlock)
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(argv []string) int {
	fs := flag.NewFlagSet("claustrum", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var g grants
	var bestEffort, showVersion, noFS bool
	var scope, unixScope, denyMode scopeMode
	var denyPorts portList
	var abiMin int
	var dev deviceOptions
	fs.Var((*stringSlice)(&g.ro), "ro", "read-only path (repeatable)")
	fs.Var((*stringSlice)(&g.rox), "rox", "read+exec path (repeatable)")
	fs.Var((*stringSlice)(&g.rw), "rw", "read+write path (repeatable)")
	fs.Var((*stringSlice)(&g.rwx), "rwx", "read+write+exec path (repeatable)")
	fs.BoolVar(&bestEffort, "best-effort", false, "degrade on older kernels")
	fs.IntVar(&abiMin, "abi-min", 0, "minimum required Landlock ABI")
	fs.Var((*scopeFlag)(&scope), "scope-signals", "confine signals to the Landlock domain (best-effort|strict)")
	fs.Var((*scopeFlag)(&unixScope), "scope-unix", "confine unix sockets to the Landlock domain (best-effort|strict)")
	fs.Var((*stringSlice)(&g.unix), "unix", "outside socket or folder of sockets that stays reachable (repeatable)")
	fs.Var(&denyPorts, "deny-tcp", "TCP port that cannot be connected to (repeatable)")
	fs.Var((*scopeFlag)(&denyMode), "deny-tcp-mode", "where --deny-tcp cannot hold (best-effort|strict)")
	fs.Var(&dev.ro, "ro-dev", "pattern of devices to open read-only (repeatable)")
	fs.Var(&dev.rw, "rw-dev", "pattern of devices to open read and write (repeatable)")
	fs.StringVar(&dev.dir, "dev-dir", "", "folder for the socket of the device patterns")
	fs.BoolVar(&noFS, "no-fs", false, "apply no path rules")
	fs.BoolVar(&showVersion, "version", false, "print version and exit")
	fs.Usage = func() { usage(os.Stderr) }

	if len(argv) > 0 {
		if f, ok := privateCommands[argv[0]]; ok {
			return f(argv[1:])
		}
	}

	if err := rejectScopeTrue(argv); err != nil {
		fmt.Fprintf(os.Stderr, "claustrum: %v\n", err)
		return exitUsage
	}
	if err := fs.Parse(argv); err != nil {
		return exitUsage
	}
	if showVersion {
		fmt.Println(version)
		return 0
	}
	cmd := fs.Args()
	if len(cmd) == 0 {
		usage(os.Stderr)
		return exitUsage
	}

	if len(denyPorts) == 0 {
		if denyMode != scopeOff {
			fmt.Fprintln(os.Stderr, "claustrum: --deny-tcp-mode needs --deny-tcp")
			return exitUsage
		}
	} else if denyMode == scopeOff {
		denyMode = scopeBestEffort
	}

	if noFS && dev.given() {
		fmt.Fprintln(os.Stderr, "claustrum: --ro-dev, --rw-dev and --dev-dir cannot be combined with --no-fs")
		return exitUsage
	}
	devPatterns, devDir, err := dev.check()
	if err != nil {
		fmt.Fprintf(os.Stderr, "claustrum: %v\n", err)
		return exitUsage
	}

	if noFS && ((scope == scopeOff && unixScope == scopeOff && len(denyPorts) == 0) || len(g.ro)+len(g.rox)+len(g.rw)+len(g.rwx) > 0) {
		fmt.Fprintln(os.Stderr, "claustrum: --no-fs needs --scope-signals, --scope-unix or --deny-tcp and cannot be combined with path grants")
		return exitUsage
	}

	// Enforce the ABI floor / availability before doing anything else.
	have := kernelABI()
	if abiMin > 0 && !abiMeetsFloor(have, abiMin) {
		fmt.Fprintf(os.Stderr, "claustrum: Landlock ABI %d < required %d; refusing to run unsandboxed\n", have, abiMin)
		return exitNoLandlock
	}
	if have < 1 && !noFS {
		fmt.Fprintln(os.Stderr, "claustrum: Landlock unavailable; refusing to run unsandboxed")
		return exitNoLandlock
	}

	// Decide on the scopes before restricting anything, so strict can refuse
	// without side effects.
	scopeABIv, scopeUnfixed := scopeABI()
	var r restrictions
	var code int
	r.signals, code = planScope(scope, scopeABIv, scopeUnfixed, os.Stderr)
	if code != 0 {
		return code
	}
	r.pathUnix, r.abstractUnix, code = planUnix(unixScope, scopeABIv, scopeUnfixed, os.Stderr)
	if code != 0 {
		return code
	}
	if !r.pathUnix {
		g.unix = nil
	}

	denyRules, filter, code := planDeny(denyMode, scopeABIv, os.Stderr)
	if code != 0 {
		return code
	}
	if denyRules {
		r.denyTCP = denyPorts
	}

	// The opener starts outside the sandbox, so before anything is confined.
	var devices, self string
	if len(devPatterns) > 0 {
		if devices, self, err = startDevices(devPatterns, devDir); err != nil {
			fmt.Fprintf(os.Stderr, noDevices, err)
		}
	}
	if devices != "" {
		// Devices come and go in folders below /dev, which may not be there yet.
		g.list = append(g.list, "/dev")
		g.rox = append(g.rox, self) // so that with-devices can run inside
		if r.pathUnix {
			g.unix = append(g.unix, devDir) // the opener's socket
		}
	}
	if err := setDeviceEnv(devices, self); err != nil {
		fmt.Fprintf(os.Stderr, "claustrum: %v\n", err)
		return exitExecFail
	}

	// The path rules and the scopes are one Landlock layer (applySandbox): a
	// separate scope layer breaks renames between directories.
	if !noFS {
		if err := applySandbox(buildRules(g), bestEffort, r); err != nil {
			fmt.Fprintf(os.Stderr, "claustrum: applying sandbox: %v\n", err)
			return exitNoLandlock
		}
	} else if err := applyNoFS(g.unix, r); err != nil {
		fmt.Fprintf(os.Stderr, "claustrum: applying scopes: %v\n", err)
		return exitNoLandlock
	}

	if filter {
		if err := installFilter(); err != nil {
			fmt.Fprintf(os.Stderr, "claustrum: closing off the denied ports: %v\n", err)
			return exitNoLandlock
		}
	}

	code, err = execCommand(cmd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "claustrum: %v\n", err)
	}
	return code
}

// startDevices starts the opener, where device patterns can work at all, and
// returns where it answers and claustrum's own real path.
func startDevices(ps []devPattern, dir string) (devices, self string, err error) {
	if self, err = os.Executable(); err == nil {
		self, err = filepath.EvalSymlinks(self)
	}
	if err != nil {
		return "", "", fmt.Errorf("claustrum's own file: %w", err)
	}
	// Asked of a process of its own: the trial installs a filter, and a thread of
	// this one that kept it could not take the filter of --deny-tcp.
	probe := exec.Command(selfBinary, "probe-devices")
	probe.Env = []string{}
	answer, err := probe.Output()
	if err != nil {
		return "", "", fmt.Errorf("asking the kernel: %w", err)
	}
	if why, no := strings.CutPrefix(strings.TrimSpace(string(answer)), "devices: unavailable: "); no {
		return "", "", errors.New(why)
	}
	if devices, err = startOpener(ps, dir); err != nil {
		return "", "", err
	}
	return devices, self, nil
}

// setDeviceEnv tells CMD where the opener is and where claustrum is. Without an
// opener both variables are removed, also those the caller had set.
func setDeviceEnv(devices, self string) error {
	for _, v := range []struct{ name, value string }{{envDevices, devices}, {envSelf, self}} {
		var err error
		if devices == "" {
			err = os.Unsetenv(v.name)
		} else {
			err = os.Setenv(v.name, v.value)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
