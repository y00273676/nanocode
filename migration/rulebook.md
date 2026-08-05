# Migration Rulebook

Version: 3

## Decisions

- Migration shape: structure-preserving port with target-native Go types.
- Compatibility boundary: CLI, Messages API, MCP, configuration discovery,
  workspace mutations, session/trace formats, hooks, sandbox decisions, and
  evaluation results are observable behavior.
- Target architecture: one flat root `main` package; filenames preserve source
  module ownership. No `internal/`, layer packages, or compatibility facade.
- Runtime: Go 1.26. Core migration dependencies are allowlisted and pinned:
  `github.com/modelcontextprotocol/go-sdk` v1.6.1,
  `github.com/anthropics/anthropic-sdk-go` v1.42.0, and
  `github.com/bmatcuk/doublestar/v4` v4.10.0, plus only their required
  transitive dependencies. Approval does not require adopting a library when
  a thin behavior-preserving adapter cannot replace more code than it adds.
- Rollback: the source revision and frozen captures identify the pre-port
  implementation after G6; B-011 removes the live Python entrypoint only after
  the full judge is frozen.

## Mappings

| Rule | Source | Target | Constraint | Validation |
|---|---|---|---|---|
| R-TYPE-01 | dataclass | concrete struct | zero value useful where possible | Go table tests |
| R-TYPE-02 | `dict[str, Any]` JSON value | `map[string]any` only at JSON boundaries | domain state uses structs | JSON fixtures |
| R-TYPE-03 | Protocol/callable capability | consumer-owned minimal interface/function type | accept interface, return struct | compile + fake tests |
| R-ERR-01 | `ToolError` hierarchy | typed errors supporting `errors.Is/As` | wrap operation context; no string-prefix routing | error tests |
| R-ERR-02 | `ToolResult` failure | `ToolResult` value | preserve serialized keys and `is_error` behavior | differential judge |
| R-ERR-03 | exception subclass/wrapping | pointer typed errors with `Unwrap` | classify wrapped errors with `errors.As`; never direct type switch | wrapped-error test |
| R-JSON-01 | Python JSON | `encoding/json` | preserve field presence, null/empty distinction and protocol spelling | golden fixtures |
| R-JSON-02 | JSON comparison | semantic JSON plus field-presence checks | key order/whitespace are ignored unless protocol-significant | differential judge |
| R-ORDER-01 | ordered dict/list | ordered slice plus lookup map when needed | never depend on Go map iteration order | repeated judge runs |
| R-CONC-01 | `ThreadPoolExecutor(max_workers=8)` | bounded goroutines | maximum 8; returned results retain request order | race + ordering tests |
| R-CONC-02 | thread/event cancellation | `context.Context` plus explicit controller state | every goroutine has a stop path | leak/race tests |
| R-FS-01 | `safe_read/write` | centralized safe file functions | atomic writes and workspace policy remain explicit | filesystem fixtures |
| R-MUT-01 | write/edit/bash | injected snapshot recorder | record before mutation; rollback semantics unchanged | recovery scenarios |
| R-HOOK-01 | declared hook bindings | data-driven bindings | no event switch added to hook runner | hook scenarios |
| R-CONFIG-01 | adapter registry | explicit ordered Go registry | provider precedence and de-duplication preserved | config fixtures |
| R-MCP-01 | dynamic tool names | `mcp__server__tool` | collision, refresh, disconnect and approval behavior preserved | MCP fixtures |
| R-DEP-01 | handwritten protocol/file algorithm | pinned allowlisted library behind a thin adapter | SDK types do not enter agent core; do not retain an equivalent handwritten implementation beside the adapter | dependency audit + parity fixtures |
| R-HTTP-01 | urllib clients | `net/http.Client` | explicit timeout; bodies closed; streaming preserved | local stub server |
| R-SEC-01 | redaction/sandbox/approval | fail-closed equivalent | assertions may not be weakened | security scenarios |
| R-CLI-01 | process CLI streams and exit | explicit stdin/stdout/stderr lifecycle | machine JSON owns stdout; signal cleanup completes; borrowed test inputs remain caller-owned | CLI differential judge |
| R-PORT-01 | uncertain semantics | `TODO(port): reason` | every marker appears in the gap inventory | repository search |

## Prohibited shortcuts

- No unapproved Go dependencies outside the pinned allowlist and its required
  transitives; do not add a library without removing the handwritten behavior
  it replaces.
- No weakened or deleted parity assertion.
- No new global singleton for snapshot, provider, registry, or session state.
- No direct filesystem mutation that bypasses the safe I/O and snapshot path.
- No silent fallback that changes observable behavior.
- No untracked `TODO(port)` or ignored compiler/static diagnostic.
- Do not remove Python production code before G6 passes. After G6, preserve
  the source revision, captures, parity report, and Go regressions.

## Gates

| Gate | Evidence | Exit condition |
|---|---|---|
| G0 Baseline | source revision, tests, evals, captures, judge mutation check | reproducible and judge detects known break |
| G1 Foundations | this rulebook, dependency map, gaps, batch queue | every unresolved gap has an owner/action |
| G2 Pilot | disposable representative port comparison | workflow findings encoded in rules/tests |
| G3 Translation | all batch outputs and independent reviews | all planned Go outputs exist; TODOs inventoried |
| G4 Compile | fmt, vet, test, race logs | zero unexplained diagnostics |
| G5 Runtime | CLI/API/MCP/config/persistence smoke logs | no unexplained startup/runtime failure |
| G6 Parity | full differential report | zero unexplained differences |

## Change log

| Version | Rules | Reason | Affected outputs |
|---|---|---|---|
| 1 | all | initial baseline and architecture decision | all Go outputs |
| 2 | R-ERR-03, R-JSON-02 | G2 pilot exposed embedded-error and JSON byte-layout traps | B-001 and all protocol outputs |
| 3 | R-DEP-01 | approved pinned MCP, Anthropic, and glob libraries with thin-adapter and no-double-implementation constraints | MCP client, Messages provider, builtin glob, `go.mod` |
