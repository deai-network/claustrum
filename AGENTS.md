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
unix sockets to the sandbox, and optional denial of TCP ports. The only seccomp
filter closes the ways round that denial. No other network rules, no namespaces.
Keep it that way unless a spec explicitly expands scope.

See `docs/` for the current design.

## License

Apache-2.0.
