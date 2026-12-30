# claustrum

*Latin **claustrum**: a bolt, bar, or lock — and by extension an enclosure or
barrier (the root of "cloister" and "claustrophobia"). It is the means by which a
space is shut off. This tool does the same for a process: it bars the filesystem,
leaving open only the paths you explicitly allow.*

Run a command confined to a filesystem allowlist, using the Linux Landlock LSM.
Unprivileged — no root, no containers, no namespaces.

## Usage

    claustrum [--ro P]... [--rox P]... [--rw P]... [--rwx P]... \
              [--best-effort] [--abi-min N] [--scope-signals[=MODE]] \
              [--scope-unix[=MODE] [--unix P]...] \
              [--deny-tcp PORT]... [--deny-tcp-mode=MODE] \
              [--ro-dev PATTERN]... [--rw-dev PATTERN]... [--dev-dir DIR] \
              -- CMD [ARGS...]
    claustrum --no-fs [--scope-signals[=MODE]] [--scope-unix[=MODE] [--unix P]...] \
              [--deny-tcp PORT]... [--deny-tcp-mode=MODE] -- CMD [ARGS...]
    claustrum with-devices -- CMD [ARGS...]
    claustrum probe-devices

| Flag | Grants |
|------|--------|
| `--ro`  | read-only |
| `--rox` | read + execute |
| `--rw`  | read + write |
| `--rwx` | read + write + execute |

`--best-effort` degrades on older kernels instead of failing. `--abi-min N`
refuses to run unless the kernel's Landlock ABI is at least `N`. Anything not
granted is denied (`EACCES`). The network is not restricted, except by
`--deny-tcp`. The path grants do not decide which unix sockets can be connected
to; see `--scope-unix`. A program that
lists its own threads (`/proc/<pid>/task`) needs `/proc` granted (`--ro /proc`).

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
value; `=true` is refused.

### Unix sockets

A server behind a unix socket (a terminal multiplexer, a key agent, a service
manager, a container daemon) acts on behalf of whoever connects, outside the
sandbox. `--scope-unix[=best-effort|strict]` confines such connections: the
command and its descendants can connect or send to a unix socket only if its
server is in their own Landlock domain, plus what `--unix` allows. The value is
written and combined as for `--scope-signals`.

The two kinds of socket depend on different kernels and are reported apart:

| Socket | Needs | Denied with | `best-effort` line on an older kernel |
|--------|-------|-------------|---------------------------------------|
| path (a file in the filesystem) | ABI 9, Linux 7.1+ | `EACCES` | `claustrum: unix path socket scoping unavailable (Landlock ABI N < 9); continuing without it` |
| abstract | ABI 6, Linux 6.12+ | `EPERM` | `claustrum: abstract unix socket scoping unavailable (Landlock ABI N < 6); continuing without it` |

`best-effort` applies what the kernel has and runs the command: **from Linux 6.12
to 7.0 abstract sockets are confined and path sockets are not.** `strict` needs
both; otherwise it prints the same lines ending in `refusing to run (strict)` and
exits 3 without running the command. Neither depends on `--best-effort`.

`--unix PATH` (repeatable) keeps outside path sockets reachable: the socket at
`PATH`, or every socket under the folder `PATH`.

- `--ro`, `--rw` and the other grants do not do this, and `--unix` grants no
  file access.
- Without `--scope-unix`, on a kernel without the path part, or when `PATH` does
  not exist, it is ignored.
- A grant holds the file that exists when the command starts. A server that
  removes and recreates its socket is reachable again only through a `--unix`
  on its folder.
- A symlink given as `PATH` grants its target. A symlink *inside* an allowed
  folder does not open a socket outside it.
- Moving or hard-linking a file from a folder without `--unix` into one with it
  fails with `EXDEV`, even within one writable grant, because the file would gain
  a right. Programs that copy on `EXDEV` (`mv`) still work; a bare `rename` does
  not. Grant `--unix` on a common parent if files have to move between folders.
- Abstract sockets cannot be allowed one by one.

Sockets the command already holds open (inherited descriptors), socket pairs and
network connections, including those to the local host, are not affected.

These ways to a socket outside stay open under `--scope-unix`:

- A server the command may reach through `--unix` can hand it an already
  connected descriptor (`SCM_RIGHTS`).
- A hard link to an outside socket that already lies in a `--unix` folder when
  the command starts is reachable. These rules do not let the command make one;
  an unsandboxed or less confined program can.
- A symlink given to `--unix` grants whatever it points at when the command
  starts. Do not pass a path the sandboxed program can repoint before the next
  launch.

### Denied TCP ports

A service on the machine that asks for no password, a database for instance, is
open to whatever runs there. `--deny-tcp PORT` (repeatable) keeps the command and
its descendants from connecting to that TCP port, **on every address**, IPv4 and
IPv6: the kernel's rules know ports only. Every other port stays free, and so
does binding and listening, also on a denied port (a server of the command's own
on such a port cannot be connected to from inside).

It needs Landlock ABI 4 (Linux 6.7+) and seccomp filters on x86-64 or arm64.
`--deny-tcp-mode=best-effort|strict` says what happens without them; the default
is `best-effort`. The value is written and combined as for `--scope-signals`, and
the mode without a `--deny-tcp` is a usage error. Nothing is printed when the
denial holds. Otherwise, on stderr:

| Missing | `best-effort` | `strict` |
|---------|---------------|----------|
| Landlock ABI 4 | `claustrum: TCP port denial unavailable (Landlock ABI N < 4); continuing without it` and nothing is refused | `...; refusing to run (strict)`, exit 3 |
| seccomp filters | `claustrum: MPTCP, TCP fast open, io_uring and 32-bit calls stay open beside the denied ports (REASON); continuing without closing them`; plain connections are refused | `claustrum: TCP port denial cannot be closed off (REASON); refusing to run (strict)`, exit 3 |

Landlock refuses a plain `connect` with `EACCES`. It does not see the other ways
to the same server, so a seccomp filter refuses them, **for every port**, with an
error programs fall back from (nothing is killed):

| Refused | Answer |
|---------|--------|
| MPTCP sockets | `EPROTONOSUPPORT` |
| SMC sockets (they fall back to TCP) | `EAFNOSUPPORT` (`AF_SMC`), `EPROTONOSUPPORT` |
| `TCP_ULP`, which on many kernels turns a TCP socket into an SMC one | `ENOPROTOOPT` |
| RDS sockets (RDS over TCP connects from the kernel) | `EAFNOSUPPORT` |
| TCP fast open: `MSG_FASTOPEN` when sending, `TCP_FASTOPEN_CONNECT` | `EOPNOTSUPP` |
| `io_uring` (it can connect without the calls above) | `ENOSYS` |
| x32 calls, and calls by an unknown convention | `ENOSYS` |
| 32-bit programs: `socketcall`, besides the above | `ENOSYS` |

What programs lose: kernel TLS (the filter cannot read which layer `TCP_ULP`
asks for; TLS libraries go on in user space), MPTCP and `io_uring` (Go and Node fall back by themselves; a
program that insists on either fails), and, for 32-bit x86 programs that make
their sockets through `socketcall` (Go's do), networking and unix sockets
altogether. Without `--deny-tcp` there is no filter and no network rule. A
claustrum inside another and programs with filters of their own work as before.

Other ways looked at and left alone: `IPV6_ADDRFORM` and reconnecting after
`AF_UNSPEC` keep a TCP socket, which Landlock checks; `TCP_REPAIR` needs
`CAP_NET_ADMIN`; BPF redirections need privileges; KCM and NBD take a socket
that is already connected; `AF_RXRPC` and TIPC do not use TCP; NFS, CIFS and 9p
connect from the kernel only for a mount, and they cannot be mounted from a user
namespace, so that needs real root.

**Not covered:**

- UDP, and every protocol that is not TCP.
- A server's **unix socket**. Many databases listen on one too (in `/tmp`, say);
  see `--scope-unix`, which needs Linux 7.1 for path sockets.
- A connection made before: a connected socket handed to the command stays
  usable, and an MPTCP socket handed in unconnected can still be connected.
- Anything outside that connects for the command: a proxy, a relay, a container
  daemon.

**Cost.** Landlock has allow rules only, one per port, so denying a port takes
some 65,500 rules. On the machine it was measured on (Linux 7.3, 32 cores) a
start took about 85 ms instead of 3 ms, and each sandbox held about 5 MB of
kernel memory until its last process ended. A claustrum inside with its own
`--deny-tcp` pays it again. Kernels below Landlock ABI 8 (before Linux 7.0) copy
the rules once per thread of claustrum while it starts: expect about 0.1 s more,
and several times the memory for that moment (an estimate, from applying them
that way on a newer kernel).

### Devices that come and go

A grant holds the files that exist when the command starts, so a camera or a
serial adapter that is plugged in later is closed, unless all of `/dev` is
granted. A device pattern names such devices instead:

    claustrum ... --rw-dev '/dev/video*' --ro-dev '/dev/ttyACM?' --dev-dir "$dir" -- CMD
    # and inside the sandbox:
    claustrum with-devices -- PROGRAM [ARGS...]

`with-devices` runs `PROGRAM`, and what it starts in turn, so that opening a
device that matches a pattern works, also one that appeared, or appeared again,
after the start. Without `with-devices` nothing is opened that the grants do not
open.

- `--ro-dev PATTERN` (read) and `--rw-dev PATTERN` (read and write), repeatable.
  A pattern lies below `/dev/`; `*` and `?` stand in its last part only, which
  needs at least one other character. No `[`, `~`, `.` or `..` parts, no `**`.
- **Character devices only.** Disks and other block devices, files, fifos,
  sockets and folders are refused, whatever their name.
- `--dev-dir DIR` is needed with them: an existing, writable folder of your own,
  in which the socket of this launch is made. It grants no file access; give
  `--rw` on it if the command is to use the folder otherwise. Under
  `--scope-unix` the sockets in it can be reached.
- The command finds `CLAUSTRUM_DEVICES` (where to ask) and `CLAUSTRUM_SELF`
  (claustrum's own path, which it may run) in its environment. A launch without
  patterns removes both.
- The sandbox also lets the names in `/dev` and below be listed, which opens
  nothing.
- Without a session that has patterns, `with-devices` says so in one line and
  runs the program as usual.

A small process, the opener, starts with the launch, outside the sandbox. It
takes a name and a mode, checks them against the patterns, opens the device
itself and hands over the open file. It confines itself to `/dev`, `/proc` and
its socket as far as the kernel's Landlock can (see the limits), and it ends when
the command's first process ends.
`with-devices` asks it through a seccomp filter on the program's calls that open
a file; every other call, and every open that no pattern matches, is decided by
the sandbox as without it.

It needs Linux 5.19 or later. `claustrum probe-devices` prints `devices: on` or
`devices: unavailable: <reason>`. A launch that cannot have the patterns says
`claustrum: devices unavailable: <reason>; running without them` and runs the
command.

**Limits:**

- The devices a pattern names are still subject to the account's own rights.
- `--ro-dev` limits reading and writing only. A device's own control calls
  (`ioctl`) work on a descriptor opened for reading, also those that change the
  device.
- A sandbox made inside a program under `with-devices` (Landlock, or claustrum
  once more) does not keep the matching devices from what runs in it: the filter
  is inherited, and the opener hands them in whatever the inner rules say.
- How far the opener confines itself depends on the kernel's Landlock version.
  Files are confined wherever Landlock is; TCP connections from Linux 6.7,
  signals and abstract unix sockets from 6.12, path unix sockets from 7.1, and
  UDP only on kernels newer still. What a kernel cannot confine stays open to
  the opener, as to any program of the account.
- An opened device stays open until the program closes it.
- When the opener is gone, opening a device is refused; the next launch starts a
  new one.
- Opening a device again through `/proc/self/fd` is refused, and so are opens by
  32-bit programs, through `io_uring`, and by a program with another root or
  other mounts.
- `with-devices` adds nothing inside `with-devices` (it says so, and the outer
  one goes on answering), and it does not work for a program that uses seccomp
  notifications itself. Tracers that rely on seccomp
  (`strace --seccomp-bpf`, proot) do not see the program's opens.
- Each open of a program under `with-devices` costs some tens of microseconds,
  and one that a pattern matches about 150.
- Patterns cannot be combined with `--no-fs`.

### No path rules

`--no-fs` applies no path rules; it needs `--scope-signals`, `--scope-unix` or
`--deny-tcp` and cannot be combined with grants (`--unix` is allowed).

### A second program: `docker-gate`

`cmd/docker-gate` is a program of its own, not part of the sandbox. It stands
between a task's programs and Docker's socket, so that the memory limits of the
containers they start and the limit of the programs themselves never add up to
more than one budget:

- every container gets a memory limit; before one starts, the task's own limit is
  lowered by that much, and raised again when Docker says that it has ended;
- a container that doesn't fit is refused, with a reason that a person can act on;
- what would pass the reckoning is refused: swarm services, plugins, builds inside
  Docker's own service. Image builds run in a builder container of the task's own;
- everything it makes carries a label, and `docker-gate end` finds and removes it by
  a record on disk, also after a crash.

`docker-gate set-budget --dir D --budget-mb N` changes the budget of the running
gate. It is refused when containers hold so much that less than 256 MB would
stay for the task's own programs. With `--keep-use`, a lowering is also refused
when those programs would keep less than they need for what they use now (their
use, without file cache, at most 90% of their limit: `no-room`), or when their
use can't be read (`use-unknown`); nothing changes then. The check and the
lowering are one step, so a container that starts at the same moment comes before
or after it.

It sets the task's own limit through a command that the caller gives it, so it
needs no rights of its own. Everything else passes unchanged. A program that can
reach Docker's real socket, or a container that is handed a folder with it, is not
held by the gate. `make gate` builds it.

`start --count-only` gives a gate without a budget: it labels what the task makes,
sets no limit and leaves builds to Docker.

#### A task whose programs see other paths

Where the task's programs live in a closed view of the machine, a path may mean
another folder for them than for Docker, or nothing at all. `start` and `serve`
are then told what the view shows, with or without a budget:

- `--map VIEW=HOST` (repeatable): what the task sees below `VIEW` lies below `HOST`;
- `--same PATH` (repeatable): `PATH` is the same folder for both;
- `--hide PATH` (repeatable): a file or folder of the machine, named as it is
  outside, that the task doesn't see although it lies in one of those. It needs
  a `--map` or a `--same`. The one exception is the gate's own socket (`D/a/d`,
  where it listens) and the folder `D/a` that holds only it: they can be mounted
  into a container although a `--hide` lies above them, since a container gets
  through them no more than the task has. Nothing else below that `--hide` is
  opened by it, no other gate's socket or folder among it, and a `--hide` that
  names `D/a`, the socket or anything in `D/a` still holds. The caller shows the
  task `D/a` read-only: the task must not be able to put something else in the
  socket's place.

All of them absolute paths without `.`, `..` or doubled slashes. With either one,
every folder that is to be mounted (a bind, a mount of type `bind`, the `device`
of a local volume that binds) is resolved as the task sees it, links included,
and Docker gets the path outside. What doesn't end in a `--map` or a `--same` is
refused with a reason; Docker's own socket is still replaced by the gate's. Also
refused are a folder that has another `--map` or `--same` below it whose place
outside is not the one the folder's own place gives, since Docker would show
other files there than the task sees, and a
path that is a `--hide`, lies below one or holds one, links outside followed; a
folder that holds Docker's socket is refused like one that holds a `--hide`. Named
volumes, images, tmpfs and devices pass. The record holds the options, so a gate
started again with `--keep` and without them judges as before. This guards
against mistakes and is no lock: a link can change between the gate's look and
Docker's mount.

`--buildx-keep-dir` is for a caller that has mounted the builder's folder
(`D-buildx`, beside the gate's folder `D`) elsewhere. It has to be there already,
a folder of this account and no link, or `start` fails with `dir-refused`. Where
the gate would remove it or make it anew (`start` without `--keep`, `stop`,
`end`), it is emptied and stays.

### A third program: `save-cache`

`cmd/save-cache` keeps the contents of saved files, encrypted with a key that
comes on standard input, in a cache folder of the account
(`…/optio-save-cache/<32 hex>`), and writes a save's archive from what it has and
what it is given. `make save-cache` builds it. Formats and rules:
[docs/2026-12-30-save-cache.md](docs/2026-12-30-save-cache.md).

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
claustrum is Landlock, plus one small seccomp filter for `--deny-tcp`: a few
hundred lines over `go-landlock`, with no other dependencies — readable end-to-end and maintained on its own
release and audit cadence.

## License

Apache-2.0.
