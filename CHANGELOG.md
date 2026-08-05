# Changelog

All notable changes to this project are documented in this file.

## [Unreleased]

### Added

- Add a bounded `spawn_agent` tool for independent read-only investigations, with
  isolated providers, messages, runtime budgets, cancellation, snapshots, and
  metrics; child agents cannot mutate files, run shell/MCP tools, or recurse.

### Changed

- Port the runtime from Python to a standard-library-only Go 1.26 binary while
  preserving the CLI, Messages API, tools, hooks, MCP, sessions, trace, sandbox,
  and deterministic evaluation contracts.
- Make Go formatting, vet, tests, race detection, offline evals, and four-target
  binary archives the default build and release gates.

### Migration

- Complete the G6 language-neutral parity report and remove the Python runtime,
  tests and PyPI metadata from the Go-only tree. Frozen captures retain the
  source evidence and are excluded from release archives.
- The installed executable remains `nanocode`. Because the repository module is
  named `zcode`, releases build with an explicit `-o nanocode` rather than
  promising a `go install` command name.

## [0.3.0] - 2026-08-04

### Added

- UI-independent side-effect approval with once/session/deny decisions, including
  MCP startup authorization and fail-closed non-interactive behavior.
- Bounded task runtime, cooperative cancellation, OS isolation backends, trace
  replay, provider fallback/circuit breaking, and production JSON CLI modes.
- Private, conflict-aware sessions with retention and optional authenticated
  encryption, plus security and optional live-model evaluations.

### Changed

- Workspace sandboxing and automatic OS isolation selection are now the defaults.
- Child processes inherit an explicit environment allowlist instead of all host
  credentials.

## [0.2.0] - 2026-08-04

### Added

- Initial packaged release of the local terminal coding agent.
- Skills, hooks, MCP, sandboxing, planning, session recovery, snapshots, and
  execution metrics.

### Packaging

- Historical Python 3.10+ package with no required runtime third-party dependencies.
- `nanocode` command-line entry point.
