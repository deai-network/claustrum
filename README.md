# claustrum

*Latin **claustrum**: a bolt, bar, or lock — and by extension an enclosure or
barrier (the root of "cloister" and "claustrophobia"). It is the means by which a
space is shut off. This tool does the same for a process: it bars the filesystem,
leaving open only the paths you explicitly allow.*

Run a command confined to a filesystem allowlist, using the Linux Landlock LSM.
Unprivileged — no root, no containers, no namespaces.

## Usage

    claustrum [--ro P]... [--rox P]... [--rw P]... [--rwx P]... \
              [--best-effort] [--abi-min N] [--scope-signals[=MODE]] -- CMD [ARGS...]
    claustrum --no-fs --scope-signals[=MODE] -- CMD [ARGS...]

| Flag | Grants |
|------|--------|
| `--ro`  | read-only |
| `--rox` | read + execute |
| `--rw`  | read + write |
| `--rwx` | read + write + execute |

`--best-effort` degrades on older kernels instead of failing. `--abi-min N`
refuses to run unless the kernel's Landlock ABI is at least `N`. Anything not
granted is denied (`EACCES`). Network is not restricted.

### Signal scoping

`--scope-signals[=best-effort|strict]` also confines signals (Landlock ABI 6,
Linux 6.12+): the command and its descendants can signal only processes in
their own Landlock domain, so `kill` on any other process of the same user
fails with `EPERM`. A bare `--scope-signals` means `best-effort`. On a kernel
without scoping, `best-effort` prints
`claustrum: signal scoping unavailable (Landlock ABI N < 6); continuing without it`
to stderr and runs the command; `strict` exits 3 without running it. The mode is
independent of `--best-effort`, which governs the path rules only. The value
needs `=` (`--scope-signals=strict`; with a space, `strict` would be taken as the
command and the flag stays best-effort); a repeated flag takes the strictest
value; `=true` is refused. Abstract unix
sockets are not scoped.

`--no-fs` applies no path rules, so only the signal scope takes effect; it
needs `--scope-signals` and cannot be combined with grants.

## Build

    make build      # static binary for the host
    make test
    make help       # all targets

Requires Linux 5.13+ with Landlock enabled.

## Why

The goal is narrow: run a process so it can only touch the files you choose —
no root, no image to build, taking effect immediately. That is useful for
sandboxing untrusted commands, AI agents and the tools they spawn, generated
code, and one-off CI steps.

The obvious alternatives each fall short for that goal:

- **Containers (Docker/Podman).** Strong isolation, but need a runtime/daemon and
  an image build (slow to iterate), and are frequently set up with root or
  elevated privileges. Heavy machinery for "deny access to these directories."
- **bubblewrap / `unshare` (mount + user namespaces).** Unprivileged in
  principle, but depend on **unprivileged user namespaces**, which are disabled
  or AppArmor-gated on many real hosts (e.g. Ubuntu 24.04+). `bwrap`'s presence
  and behaviour also vary across machines (absent, setuid, or profile-gated), so
  it is fragile to rely on across a fleet — and shipping your own copy still
  needs the kernel feature the host may forbid.
- **Landlock directly.** The right primitive: a kernel access-control mechanism
  that *any* unprivileged process can apply to itself, present and working on
  essentially every modern kernel (5.13+), independent of namespaces and
  AppArmor gates. It was the only mechanism available without root on every host
  we tested.

### Why a new tool, rather than `landrun` or `sandboxec`?

Both existing CLIs are thin wrappers over the same maintained
[`go-landlock`](https://github.com/landlock-lsm/go-landlock) library, and each
has a drawback for use as a *pinned, audited* security dependency:

- [`landrun`](https://github.com/Zouuup/landrun) is popular but effectively
  unmaintained, with open sandbox-escape and correctness issues and no active
  fork.
- [`sandboxec`](https://github.com/sandboxec/sandboxec) is maintained but broad:
  network rules, IPC scoping, an MCP server, cross-platform backends, and a large
  dependency tree spread across two repositories.

For a boundary you pin, audit, and vendor, the smallest trust surface wins.
claustrum is **filesystem-only**, a few hundred lines over `go-landlock`, with no
other dependencies — readable end-to-end and maintained on its own
release and audit cadence.

## License

Apache-2.0.
