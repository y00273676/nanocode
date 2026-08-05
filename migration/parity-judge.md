# Parity Judge

## Scope

- Source: `python3.13 nanocode.py` and `python3.13 -m evals`.
- Target: `go run .` and the Go evaluation entry mode.
- Platforms: macOS and Linux where platform-specific behavior is claimed.
- Inputs: CLI argv/stdin, environment, temporary workspace, local HTTP/SSE
  provider fixture, stdio/HTTP MCP fixtures, config and persistence fixtures.
- Outputs: exit code, normalized stdout/stderr, provider/MCP transcripts,
  workspace manifest, session JSON, trace JSONL, and eval summary.
- Excluded: wall-clock performance and exact ANSI behavior when stdout is not a
  TTY; these are checked by invariants rather than byte equality.

## Normalization

- timestamps: replace recognized ISO/epoch timestamps with `<TIME>`.
- UUID/correlation/approval IDs: replace with stable per-run tokens.
- paths: replace temporary and repository roots with `<TMP>` and `<ROOT>`.
- ordering: preserve protocol arrays; sort only explicitly unordered manifests.
- floats: exact for counters/costs unless a scenario declares tolerance.
- environment: start from an allowlisted deterministic environment.
- error output: normalize paths/IDs only; wording and error type remain exact.
- ANSI: compare stripped output for non-TTY scenarios; TTY scenarios compare
  token classes and important text.

## Required scenario groups

| ID | Behavior | Required invariant |
|---|---|---|
| J-CLI | help/version/diagnose/prompt/json/invalid argv/REPL commands | exit, stream, JSON schema and state transitions match |
| J-API | Anthropic/OpenRouter request, SSE assembly, retry, usage | headers/body/events/retry classification match |
| J-TOOL | schema validation, read/write/edit/patch/glob/bash | result blocks, side effects and errors match |
| J-ROLLBACK | failed parallel mutation batch | workspace restored and recovery metrics match |
| J-APPROVAL | once/session/deny/unavailable/side-effect metadata | decisions, caching and audit phases match |
| J-CONFIG | Cursor/Claude/Codex skills/hooks/MCP discovery | precedence, matching and normalized objects match |
| J-MCP | stdio/HTTP initialize/list/call/refresh/disconnect | JSON-RPC, qualified names and recovery match |
| J-PLAN | plan parsing/nudges/memory compression | messages and state match |
| J-SESSION | save/resume/revision conflict/Fernet integrity/expiry/corruption | persisted schema and recovery match bidirectionally; one-bit authentication-tag tampering never restores prior history |
| J-TRACE | redaction/rotation/failure replay | no secret leakage; summaries and retention match |
| J-SANDBOX | traversal/symlink/network/shell/resource policy | allow/deny and failure types match |
| J-EVAL | all offline evaluation cases | same pass/fail and aggregate metrics |

## Final suite classification

- Source baseline: 161/161 tests pass on Python 3.13; offline eval 13/13.
- 132 cases are candidates for behavior-equivalent Go tests.
- 29 cases are coupled to Python imports/mocks and must be represented by
  language-neutral fixtures or target-specific unit tests.
- The neutral CLI/eval judge has 14 scenarios and the external integration
  judge has 28 scenarios spanning every required group.

## Integrity checks

- [x] Source suite passes unchanged (`python3.13 -m unittest discover tests`).
- [x] Neutral CLI scenario captures are committed.
- [x] Harness passes against unchanged source.
- [x] A mutation changing a required field/value makes the harness fail.
- [x] Harness emits machine-readable JSON diffs.
- [x] Scenarios avoid source-language imports.

## Exit conditions

G0 requires all integrity checks above. G6 additionally requires every required
scenario on both implementations, zero unexplained diffs inside the declared
compatibility boundary, bidirectional Python and Go session compatibility,
`go test ./...`, `go vet ./...`, and `go test -race ./...`. G6 passed with 14
CLI/eval scenarios, 28 integration scenarios, and 16 mutation checks. Invalid
Python-only regular expressions and malformed legacy JSON remain explicit
fail-closed input boundaries rather than silently weakened behavior.
