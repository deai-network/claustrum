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

## docker-gate

`cmd/docker-gate` is a second program with a module-internal package of its own; it
shares no code with the sandbox, and the sandbox's scope above doesn't change by it.

- One promise: the task's own limit plus what its containers hold is never above the
  budget. When something starts, the task's limit goes down first; when something
  ends, it goes up after Docker has said so. `ledger.go` keeps the books, and a
  model test (`ledger_model_test.go`) tries orders of events.
- Docker's answer decides, never an event's name: after each event the container is
  looked at.
- Every command prints one line of JSON (`main.go`); callers go by the codes.
- With `--map` or `--same` no path reaches Docker to be mounted that wasn't resolved
  as the task sees it (`paths.go`), and none that holds what the task sees
  differently or not at all (another `--map` or `--same` below it, a `--hide`, Docker's socket).
  The gate's own socket `D/a/d` and `D/a` can be mounted although a `--hide` lies above
  them; the gate puts nothing but the socket into `D/a`, and it has to stay so.
  Without them nothing about paths changes.
- Tests run against a fake Docker (`fake_test.go`), never a real one.

## save-cache

`cmd/save-cache` is a third program; it shares no code with the sandbox or the gate.
It keeps the contents of saved files, encrypted, in a cache folder of the account.
Its formats and rules are in `docs/2026-12-30-save-cache.md`: change both together.

- The cache costs time when it fails, never work: what is read from it is checked,
  and a failure is one line with a code (`main.go`).
- The key comes on standard input: never an argument, an environment variable, a
  file or an error text.
- On the disk no file name and no readable text; texts name no path below the
  cache's folder.
- `--cache` takes only a folder `optio-save-cache/<32 hex>`.
- Go's own library and `golang.org/x/sys`, nothing else.
- Tests use `kit_test.go` (a store in memory, a builder for lists, the engine's
  input) and folders of their own. `wholekit_test.go`, `whole_test.go` and
  `kill_test.go` run the whole program on a real disk, also as a process that is
  killed.

## License

Apache-2.0.
