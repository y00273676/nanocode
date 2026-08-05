# G2 Disposable Pilot Report

Scope: `errors.py` and `result_types.py`, comparing a mechanical exception
embedding port (A) with a target-native typed error port (B). No pilot code was
retained in the repository.

## Evidence

- Both prototypes compiled with Go 1.26.
- A failed the wrapped-error contract: a fatal error wrapped with `%w` was
  classified as `internal_error`.
- B passed the same wrapped-error test using pointer errors, `Unwrap`, and
  `errors.As`.
- B also passed checks for rich-content precedence and the source's observable
  retry-exhausted fields (`metadata.attempts` plus constant `retries: 3`).

## Process changes

- Added R-ERR-03: pointer typed errors, `Unwrap`, and `errors.As` are mandatory.
- Added R-JSON-02: compare JSON semantically while preserving field presence.
- Added gaps for the retry-count inconsistency and malformed legacy JSON.
- Formal B-001 must cover wrapped errors, empty/non-empty content blocks,
  content-plus-block precedence, success `is_error` absence, retry attempts 1/5,
  and malformed legacy fields.

Exit decision: G2 passes. The pilot successfully rejected the mechanical
translation and changed the formal migration rules before production fan-out.
