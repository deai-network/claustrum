# claustrum

Run a command confined to a filesystem allowlist, using the Linux Landlock LSM.
Unprivileged — no root, no containers, no namespaces.

## Usage

    claustrum [--ro P]... [--rox P]... [--rw P]... [--rwx P]... \
              [--best-effort] [--abi-min N] -- CMD [ARGS...]

| Flag | Grants |
|------|--------|
| `--ro`  | read-only |
| `--rox` | read + execute |
| `--rw`  | read + write |
| `--rwx` | read + write + execute |

`--best-effort` degrades on older kernels instead of failing. `--abi-min N`
refuses to run unless the kernel's Landlock ABI is at least `N`. Anything not
granted is denied (`EACCES`). Network is not restricted.

## Build

    make build      # static binary for the host
    make test
    make help       # all targets

Requires Linux 5.13+ with Landlock enabled.

## License

Apache-2.0.
