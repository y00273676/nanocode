# Changelog

All notable changes to this project are documented in this file.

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

- Python 3.10+ package with no runtime third-party dependencies.
- `nanocode` command-line entry point.
