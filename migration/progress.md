# Migration Status

- Stage: G7 Go-only release gate passed
- Last passing gate: G7 release
- Rulebook version: 2
- Source baseline revision: e7a9a87e8e89d314f51c623de3e43527c6ae82b9
- Target revision: working tree

## Queue

- Passed: G0 through G7; B-001 through B-011
- In progress: none
- Failed: none
- Regenerate: none

## Judge

- Passing source checks: 161 unit tests, 13 offline eval scenarios, 14 neutral CLI/eval scenarios, 28 external integration scenarios
- Passing target checks: 14 neutral CLI/eval scenarios and 28 external integration scenarios with zero differences
- Integrity mutations: 16/16 detected
- Failing scenarios: none recorded
- Blind spots: CPU/AS/NPROC limits retain platform unit/cross-build coverage; the external resource oracle uses stable RLIMIT_FSIZE behavior on macOS/Linux

## Decisions and risks

- Compatibility boundaries: Python-only regex constructs and malformed legacy JSON fail closed with stable structured errors.
- Rollback readiness: source revision and frozen captures remain recorded; B-011 is complete.
- Internal boundary: cancellation can close process-owned `os.Stdin`; an arbitrary
  borrowed blocking `io.Reader` is deliberately not closed (F-057/G-019).

## Review findings

- F-001 explicit empty legacy result fields: fixed and regression-tested.
- F-002 explicit zero retry delay: fixed with `BaseDelaySet` and regression-tested.
- F-003 native `[]string` enum: fixed and regression-tested.
- F-004 process-group cancellation: fixed with Unix process groups and regression-tested.
- F-005 cancellation reset parent loss: fixed and regression-tested.
- F-006 new-file diff round trip: fixed and regression-tested.
- F-007 undo directory false success: fixed and regression-tested.
- F-008 atomic write replacing symlink: fixed and regression-tested.
- F-009 unsupported Python regex fallback: fail-closed with G-011 tracked and tested.
- F-010 empty hook updatedInput priority: fixed and regression-tested.
- F-011 hook JSON list formatting: fixed and regression-tested.
- F-012 ordinary hook login shell: fixed and regression-tested.
- F-013 malformed MCP args filtering: changed to fail-closed and tested.
- F-014 trailing JSON acceptance: fixed and tested for hooks and MCP.
- F-015 through F-017 trace timeline/strict JSON/stable order: fixed and tested.
- F-018 typed nested trace redaction: fixed and tested.
- F-019 streaming API idle-timeout parity: fixed and tested.
- F-020 unsupported trace leaf preservation: fixed and tested.
- F-021 non-finite trace float preservation: fixed and tested.
- F-022 through F-027 MCP lifecycle/bounds/generation findings: fixed and tested.
