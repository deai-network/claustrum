# AGENTS.md

Conventions for agents working in this repository.

## Documentation layout

- Specs and plans live **directly under `docs/`**, in a flat layout:
  `docs/YYYY-MM-DD-<topic>-design.md`, `docs/YYYY-MM-DD-<topic>-plan.md`.
- Do **not** create nested tool-specific directories (e.g. no
  `docs/superpowers/specs/`). Keep `docs/` flat.

## Project

Claustrum is a minimal, single-purpose CLI that confines a command to an explicit
filesystem allowlist using the Linux Landlock LSM. Scope is deliberately narrow:
**Landlock**: the filesystem allowlist, plus optional confinement of signals and
unix sockets to the sandbox, optional denial of TCP ports, and optional devices
named by pattern. Seccomp serves two of these only: a filter that completes the
TCP denial, and the notifications of `with-devices`. No other network rules, no
namespaces.
Keep it that way unless a spec explicitly expands scope.

See `docs/` for the current design.

## Device patterns

- `devices.go`: the patterns and the messages; `testdata/device-patterns.json`
  holds the cases of accepted and refused patterns, shared with callers.
- `opener.go`: the process outside the sandbox. It believes nothing it is told:
  it decides on what it opened itself, and only ever hands out character
  devices.
- `withdevices.go`: the supervisor inside. It is no safety boundary: what it
  does not get from the opener it leaves to the kernel.
- Without a pattern a launch behaves and writes to stderr as before.
- Tests of a whole launch need `/dev/full`; where the test process may not open
  it they are skipped, so run them in a container without a network and with its
  default protections.

## License

Apache-2.0.
