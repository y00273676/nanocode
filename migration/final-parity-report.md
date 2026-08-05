# Final Parity Report

- Date: 2026-08-05
- Source revision: `e7a9a87e8e89d314f51c623de3e43527c6ae82b9`
- Target: `codex/python-to-go` working tree before B-011 cleanup
- Source capture SHA-256: `146222f5c956fe1bd73d6688506f03688f1d0f57b402dd00bb9230a6a16df9bd`
- Integration capture SHA-256: `3d95a7c041aa5694647c4adece8996f1d2bde20401d696daa4f1e47776474879`

## Gates

| Evidence | Result |
|---|---|
| Python source unit suite | 161/161 pass |
| Python source offline eval | 13/13 pass; 17 rounds; 300/150 tokens; 100% completion/recovery |
| Neutral CLI/eval judge, source | 14/14; zero differences |
| Neutral CLI/eval judge, Go | 14/14; zero differences |
| Fresh source integration capture | 39,065 bytes; byte-identical to frozen capture |
| External integration judge, Go | 28/28; `differences=[]` |
| Judge integrity mutations | 16/16 rejected with exit 1 and one machine-readable difference |
| Go fmt/vet/test/race | pass |
| Go offline eval | 13/13 pass |
| Four-target release archives | macOS/Linux amd64/arm64 pass |

## Required groups

All declared groups have mechanical evidence: CLI, API, tools, rollback,
approval including unavailable responders, Cursor/Claude/Codex configuration,
stdio and HTTP MCP, planning/compression, plaintext and Fernet sessions, trace
redaction/rotation/failure replay, sandbox traversal/network/timeout/resource,
and offline evaluations.

The source session schema has no standalone persisted checksum. Integrity is
represented by revision-conflict protection for writes and Fernet HMAC for
encrypted checkpoints; the judge proves that one-bit authentication-tag
tampering never restores prior history.

## Compatibility boundaries

Python-only regular-expression constructs and malformed legacy JSON are
rejected with stable structured errors. Arbitrary external map insertion order
cannot be reconstructed after decoding and is normalized deterministically.
These boundaries are explicit and fail closed; no unexplained differences
remain in the declared G6 scenarios.
