# Claustrum — Design

This spec was written against the following baseline:

**Base revision:** initial commit on branch `main` (repository created 2026-06-09T11:25:22Z; this spec is part of the first commit)

## Summary

Claustrum is a small, single-purpose command-line tool that confines a command
to an explicit filesystem allowlist using the Linux **Landlock** LSM. It applies
a Landlock ruleset to itself, then `exec`s the target command. The command and
every descendant process inherit the restriction and can only access the paths
that were explicitly granted; everything else returns `EACCES`.

It runs **unprivileged** — no root, no setuid, no user namespaces, no mount
namespaces, no daemon. The only requirement is a kernel with Landlock enabled
(Linux 5.13+), which is available to any process regardless of privilege.

```
claustrum [--ro P]... [--rox P]... [--rw P]... [--rwx P]... \
          [--best-effort] [--abi-min N] -- CMD [ARGS...]
```

## Motivation

Restricting what a process can read and write on the filesystem normally means
containers, bind mounts, or privileged sandboxing tools — all of which need root,
a pre-installed runtime, or a kernel feature (unprivileged user namespaces) that
is frequently disabled or gated by security policy.

Landlock sidesteps all of that: it is an access-control mechanism that **any**
unprivileged process can apply to itself, enforced by the kernel, irreversible
once set, and inherited across `execve`. It is the right primitive for "run this
command, but it may only touch these directories."

Existing CLI wrappers for Landlock exist but are either unmaintained or carry a
large dependency surface and scope (network rules, IPC scoping, MCP servers,
cross-platform backends) beyond a minimal filesystem jail. Claustrum is
deliberately narrow: **filesystem allowlist, nothing else.** A small, auditable
tool is easier to trust as a security boundary and easier to pin and vendor.

## Non-goals (v1)

- **No network restrictions.** Landlock ABI 4+ can restrict TCP bind/connect;
  claustrum does not. Network confinement is a separate concern and belongs to a
  separate mechanism.
- **No seccomp.** Syscall filtering is out of scope.
- **No namespaces.** No mount/PID/UTS/net isolation. Claustrum does not hide or
  remap paths; it denies access to them. A denied path still exists and is
  `stat`-visible; opening/reading/writing it fails with `EACCES`.
- **No IPC/abstract-socket scoping** (Landlock ABI 6). Out of scope for v1.

These omissions keep the audit surface minimal. They can be revisited in later
versions if a concrete need appears.

## CLI contract

### Path grants

Each flag grants a set of access rights on a path hierarchy (a directory grants
the rights to everything beneath it). Flags are repeatable.

| Flag    | Rights granted                       | Typical use                        |
|---------|--------------------------------------|------------------------------------|
| `--ro`  | read                                 | read-only data directories         |
| `--rox` | read + execute                       | system binaries and libraries      |
| `--rw`  | read + write                         | scratch / working data             |
| `--rwx` | read + write + execute               | a working tree that runs scripts it writes |

A path passed to a grant that does not exist is **ignored** (treated as
"grant nothing"), so allowlisting an optional path never causes a hard failure.

### Behavior flags

- `--best-effort` — On a kernel that does not support every requested access
  right (older Landlock ABI), mask the unsupported rights and apply what is
  available, rather than failing. Without this flag, an unsupported request is a
  hard error.
- `--abi-min N` — Require the running kernel to support **at least** Landlock
  ABI version `N`. If the kernel's ABI is lower, claustrum exits with a distinct
  error code and does **not** exec the command. This lets a caller demand a
  guaranteed enforcement floor (e.g. "refuse to run unsandboxed").

### Separator and command

`--` terminates claustrum's own flags; everything after it is the command and
its arguments. Claustrum `exec`s the command (replacing its own process image),
so the command inherits claustrum's environment unchanged and its exit status
propagates directly to claustrum's caller.

### Exit codes

| Code | Meaning                                                              |
|------|---------------------------------------------------------------------|
| 0..N | the command ran; this is the command's own exit status              |
| distinct code | Landlock unavailable, or below `--abi-min` floor (command NOT run) |
| distinct code | usage error (bad flags/arguments) (command NOT run)        |

The distinct "Landlock unavailable / below floor" code is the contract a caller
relies on to **fail closed**: if sandboxing could not be guaranteed, the command
was not executed.

## Ruleset model and semantics

- **Allowlist-only, default-deny.** Only the granted hierarchies are accessible.
  Anything not granted is denied.
- **Single restriction step.** Claustrum applies all filesystem rules in one
  `RestrictPaths` operation. Because it issues only filesystem rules (no separate
  network restriction step), the Landlock `REFER` right is preserved, so renames
  and hard links **within** the allowed hierarchies continue to work. (Tools that
  combine filesystem and network restriction in separate steps can drop `REFER`
  and break cross-directory renames; claustrum avoids that by construction.)
- **`no_new_privs`.** Claustrum sets `PR_SET_NO_NEW_PRIVS` before restricting, as
  Landlock requires. This also means setuid bits on anything exec'd afterward do
  not elevate.
- **Irreversible and inherited.** Once applied, the restriction cannot be relaxed
  by the command or any descendant; it is inherited across `fork` and `execve`.
- **Runtime ABI probe.** Claustrum queries the supported Landlock ABI at startup
  and maps requested rights to what the kernel supports, honoring `--best-effort`
  / `--abi-min`. It opts into `truncate` (ABI 3) when the kernel supports it.

### Caveats (inherent to Landlock)

- File descriptors opened **before** the restriction is applied are not governed
  by it. Claustrum restricts before `exec`, so the command starts with no
  pre-opened handles to sensitive paths.
- Landlock governs filesystem **operations**, not path resolution metadata. A
  denied path is still visible to `stat`; only access (open/read/write/exec)
  fails. Claustrum denies access; it does not hide existence.

## Implementation

- **Language:** Go.
- **Core dependency:** `github.com/landlock-lsm/go-landlock` — the Landlock
  binding maintained alongside the kernel feature. It carries the ABI-version
  detection and best-effort logic, which is the kernel-version-sensitive part
  best left to a maintained library. Claustrum is a thin adapter over it:
  flag parsing, rights mapping, and `exec`.
- **Build:** fully static via `CGO_ENABLED=0`. No libc dependency; the binary
  runs on any Linux of the target architecture.
- **Targets:** `linux/amd64` and `linux/arm64`, cross-compiled from a single host
  via `GOARCH` (no per-architecture build runners required).

## Distribution

Claustrum is distributed as **source with tagged releases**. Consumers that need
a binary build it from a pinned tag with a Go toolchain (`CGO_ENABLED=0 go build`,
optionally cross-compiling for the target architecture). No prebuilt binaries are
required; a static binary falls out of a standard Go build. Tagged releases
additionally carry prebuilt static binaries (amd64, arm64) with checksums for
convenience.

## Developer interface (Makefile)

A **top-level `Makefile`** is the canonical entry point for all common
operations. The default target is `help`. Required targets:

| Target    | Purpose                                                                 |
|-----------|-------------------------------------------------------------------------|
| `help`    | **Default.** List every target and the tunable variables (e.g. `GOARCH`, output dir, version/tag), with a one-line description each. |
| `build`   | Build the static binary (`CGO_ENABLED=0`) for the host arch by default; honor a `GOARCH`/`GOOS` override for cross-compilation. Output to a predictable path. |
| `test`    | Run the full test suite.                                                |
| `release` | Cut a tagged release: build static binaries for amd64 and arm64, produce checksums, create and push the git tag, and publish the GitHub release with the artifacts attached. Version/tag supplied via a variable. |

Supporting targets (`clean`, `fmt`, `lint`, `install`) may be added but are not
required by this spec. Every operation a developer or CI needs must be reachable
through a make target — no undocumented ad-hoc commands.

## Testing

- **Enforcement:** a sandboxed command receives `EACCES` for a path outside the
  allowlist and succeeds for a path inside it (golden cases for `--ro`, `--rox`,
  `--rw`, `--rwx`).
- **`--abi-min`:** on a kernel below the requested floor, claustrum exits with the
  "below floor" code and does not run the command.
- **`--best-effort`:** unsupported rights are masked rather than causing failure.
- **Exit-code contract:** the "Landlock unavailable / below floor" code is
  returned in the right conditions; the command's own exit status propagates in
  the success path.
- **Exec semantics:** arguments after `--` reach the command verbatim; the
  environment is passed through unchanged.

## Security considerations

- Claustrum is a confinement boundary, not a privilege boundary: it reduces what
  a process can reach, enforced by the kernel. It does not defend against kernel
  vulnerabilities or an already-privileged local attacker.
- The trust surface is claustrum's own (small) adapter plus `go-landlock` and the
  kernel's Landlock implementation. Keeping the tool narrow is a deliberate
  security property.

## Future (out of scope now)

- Optional network rules (Landlock ABI 4+).
- Optional IPC/abstract-socket scoping (ABI 6).
- A config-file form of the allowlist, if invocations grow unwieldy.

These are explicitly deferred; v1 ships the filesystem jail only.
