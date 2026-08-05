# Review Findings

## F-001 — resolved

- Batch: B-001, `result_types.go`
- Severity: P1
- Contract: R-JSON-01 field presence and empty-value distinction.
- Evidence: Python preserves explicit empty `message` and `type`; Go treated
  them as absent.
- Fix: default only when the key is absent; added regression coverage.

## F-002 — resolved

- Batch: B-001, `retry.go`
- Severity: P1
- Contract: source supports `base_delay=0` to disable waiting.
- Evidence: Go zero value was replaced with one second.
- Fix: added an explicit presence bit and a zero-delay regression test.

## F-003 — resolved

- Batch: B-001, `tool_spec.go`
- Severity: P2
- Contract: R-TYPE-01 target-native values and schema enum behavior.
- Evidence: a native `[]string` enum rejected all values.
- Fix: normalize `[]string` to JSON values and test acceptance.

## F-004 — resolved

- Batch: B-002, `runtime_control.go`
- Severity: P1
- Contract: R-CONC-02 process-tree cancellation.
- Fix: platform process-group setup/termination plus a live grandchild test.

## F-005 — resolved

- Batch: B-002, `runtime_control.go`
- Severity: P1
- Contract: R-CONC-02 parent context propagation.
- Fix: retain the original parent across reset and test upstream cancellation.

## F-006 — resolved

- Batch: B-002, `patch_utils.go`
- Severity: P1
- Contract: G-012/R-FS-01 diff generation and application parity.
- Fix: handle `-0,0` hunks and test generated new-file round trips.

## F-007 — resolved

- Batch: B-002, `snapshots.go`
- Severity: P1
- Contract: R-MUT-01 exact rollback with retryable failure.
- Fix: reject non-regular replacements of missing paths and retain the snapshot.

## F-008 — resolved

- Batch: B-002, `fs_utils.go`
- Severity: P2
- Contract: R-FS-01 source symlink write behavior.
- Fix: atomically replace the resolved target while retaining the link entry.

## F-009 through F-014 — resolved

- Batch: B-003
- Severities: five P1, one P2
- Contracts: G-011/R-SEC-01, R-JSON-01/02, R-CONFIG-01, hook process compatibility.
- Findings: unsupported-regex fallback, empty input rewrite priority, hook JSON
  spacing, login-shell drift, partial MCP arg filtering, and trailing JSON.
- Fixes: fail closed for unsupported RE2 patterns with G-011 tracked; restore
  Python truthiness and JSON text formatting; use non-login shell normally;
  reject malformed MCP args and any trailing config content. All have tests.

## F-015 through F-017 — resolved

- Batch: B-004, trace replay
- Severities: two P1, one P2
- Findings: approved decisions were omitted from the audit timeline, JSONL lines
  with trailing garbage were accepted, and map iteration made CLI replay output
  nondeterministic.
- Fixes: include every approval decision, require exactly one JSON value per
  line, and preserve first-seen session/task order. Regression tests cover all
  three cases.

## F-018 — resolved

- Batch: B-004, `trace_logger.go`
- Severity: P1
- Contract: recursive secret redaction applies to every mapping/sequence shape.
- Fix: sanitize typed Go maps and slices recursively before encoding; added a
  nested `map[string]string` leak regression test.

## F-019 — resolved

- Batch: B-004, `model_provider.go`
- Severity: P1
- Contract: API timeout is an idle socket-I/O timeout, not an SSE total lifetime.
- Fix: replace `http.Client.Timeout` with dial, header, TLS, and per-read/write
  idle deadlines; a stream longer than the timeout now passes while each event
  arrives before the idle deadline.

## F-020 — resolved

- Batch: B-004, `trace_logger.go`
- Severity: P2
- Contract: unsupported trace leaves use a type placeholder instead of dropping
  the entire audit event.
- Fix: the sanitizer emits `<TypeName>` leaves and preserves non-ASCII/HTML text
  without Go's optional HTML escaping. Regression coverage verifies the event.

## F-021 — resolved

- Batch: B-004, `trace_logger.go`
- Severity: P2
- Contract: no unsupported trace leaf may drop the enclosing audit event.
- Fix: non-finite floating-point values are represented by a typed placeholder;
  typed nested coverage includes `NaN`.

## F-022 through F-027 — resolved

- Batch: B-005
- Severities: four P1, two P2
- Findings: stdio exit/last-response race; non-cancellable request serialization;
  refresh collision errors that disappear while invalid state persists; nil-context
  panics in HTTP SSE/delete paths; and stderr retention bounded by lines but not
  total bytes.
- Fixes: drain stdout before classifying process exit, make serialization
  context-aware, retain rebuild errors until a successful index rebuild, normalize
  public nil contexts, and enforce a total stderr byte ceiling while continuing to
  drain the pipe. Generation-aware serialization rejects waiters from a restarted
  transport. Deterministic lifecycle and race regressions cover all six findings.

## F-030 through F-039 — resolved

- Batch: B-006
- Severities: four P1, six P2
- Findings: missing composition factory; swallowed MCP refresh failures; stale
  MCP backend replacement; recursive glob symlink, hidden-segment, and trailing
  directory semantics; unsupported Python regex constructs; signal exit codes;
  tool-result serialization failure; and invalid UTF-8 acceptance.
- Fixes: add `MakeRegistry` with explicit snapshot injection; propagate schema
  errors; replace current MCP generation atomically; use sandbox-aware, cycle-safe
  segment traversal; fail unsupported regex syntax with tracked G-017; preserve
  Unix negative signal codes; convert serialization failures to structured
  `internal_error`; and reject invalid UTF-8. All findings have regressions.

## F-040 through F-044 — resolved

- Batch: B-007
- Severities: three P1, two P2.
- Findings: default batch/agent tool output bypassed `PrintToolResult`; `/trace`
  truncated non-failure paths containing spaces; all provider errors inflated API
  failure metrics; map-key sorting and Go formatting changed tool previews; and
  internally-created cancellation tokens leaked their watcher goroutine.
- Fixes: route both default output paths through the CLI formatter and injected
  writer; preserve the entire non-`failures` trace argument; count only retryable
  provider failures as the Python loop does; use Python-shaped rendering plus
  declared parameter order and document G-004's unrecoverable external-map
  boundary; cancel only internally-owned tokens at turn exit. Regression tests
  cover each contract.

## F-045 through F-053 — resolved

- Batch: B-008
- Severities: three P0/P1 lifecycle faults and six P1/P2 compatibility faults.
- Findings: a typed-nil MCP manager crossed an interface boundary and panicked
  before either CLI mode could start; the handwritten parser differed from
  `argparse`; SIGINT could terminate before cleanup; character devices such as
  `/dev/null` were treated as TTYs; EOF emitted an extra REPL separator;
  diagnosis accepted null MCP container fields and randomized server-error
  order; noninteractive fd 1 output could corrupt its sole JSON record; normal
  cancellation did not stop its watcher; and main wired the obsolete tool
  formatter.
- Fixes: only assign an MCP interface after manager construction; emulate the
  observable argparse cases (help priority, unique abbreviations, equals forms,
  and option-valued prompt rejection); use signal contexts, terminal ioctls, and
  a cancellable single-reader handoff; retain ordered JSON object members for
  diagnosis; redirect Unix fd 1 behind a process mutex for noninteractive runs;
  cancel explicitly-created tokens; and route main tool output through declared
  parameter order. Focused lifecycle, parser, TTY, null-config, and MCP-free
  REPL tests plus race and Linux cross-build coverage were added.

## F-054 through F-056 — resolved

- Batch: B-008
- Severities: two P1, one P2.
- Findings: idle cancellation closed arbitrary caller-owned readers; stdout
  restoration could wait forever while a background descendant retained fd 1;
  and explicit boolean-option errors differed from argparse quoting, canonical
  option names, and sequential precedence.
- Fixes: only real process `os.Stdin` is close-on-cancel while borrowed readers
  remain caller-owned; stdout capture closes its discard endpoint before
  waiting; and parser errors use Python-shaped repr and sequential handling.
  Ownership, inherited-fd, parser and race regressions pass. F-057/G-019 records
  the borrowed blocking-reader boundary outside the executable contract.

## F-060 through F-067 — resolved

- Batch: B-009
- Severities: four P1, three P2, one P3.
- Findings: the repair eval used `false`/`true` rather than the same real test;
  a duration literal was nanoseconds; safety cases did not assert structured
  results; refresh/compression/resume checks were incomplete; the eval CLI was
  not ported; and aggregate/known-break assertions were weaker than the source.
- Fixes: use one real shell test before and after repair, seconds-based timeout,
  exact failure types, stale-schema/fixed-summary/final-checkpoint checks, a
  stable `RunEvalCLI`, and exact case IDs, metrics, and gate mutation tests.

## F-068 through F-071 — resolved

- Batch: B-009
- Severities: three P1, one P2.
- Findings: compression checked only one fixed section; final resume load could
  accept the old checkpoint; shell output leaked around the eval report; and
  exact totals trusted the aggregate under test.
- Fixes: assert every fixed section and retained content, verify final messages,
  plan and metadata, isolate each case's process fd 1, and independently derive
  aggregate counters from case metrics.

## F-080 through F-090 — resolved release audit

- Batch: B-010/B-011
- Severities: two P0, five P1, four P2.
- Findings: full G6 neutral coverage is incomplete; default Make/CI/package
  paths still target Python; product documentation describes the old runtime;
  Fernet/rlimit/regex boundaries conflict with claims; the module's default
  binary name is `zcode`; macOS/Linux native release gates, reproducible
  archives and checksums are absent; version provenance and ignore rules are
  incomplete; and the durable queue lacked release/cleanup batches.
- Fixes: B-010 moved defaults, CI, reproducible four-target archives and
  documentation to Go. Fernet and resource limits were implemented with the
  standard library; version and artifact checks are mechanical. G6 then froze
  complete differential evidence before B-011 cleanup.

## F-091 through F-097 — resolved G6 judge audit

- Batch: B-010.
- Severities: four P1, three P2.
- Findings: tool-result hashes and secret channels were incompletely compared;
  hook fixtures used the wrong root schema; encrypted sessions lacked external
  bidirectional evidence; and fresh captures could differ from the frozen file.
- Fixes: compare full hashes and all secret-bearing channels; execute real
  trusted hooks; exercise Python↔Go Fernet recovery, wrong keys and tag
  tampering; and require byte-identical fresh source captures.

## F-110 through F-112 — resolved platform and MCP audit

- Batch: B-010.
- Severities: two P1, one P2.
- Findings: resource-helper parsing lacked an injectable failure seam; release
  archive negative cases were incomplete; and HTTP MCP `isError` truthiness
  differed for non-boolean JSON values.
- Fixes: add parse/failure regressions, strict release allowlist/matrix checks,
  and source-compatible JSON truthiness plus an external mutation oracle.
