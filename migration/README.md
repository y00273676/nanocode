# Python to Go migration

This directory is the durable evidence for the completed nanocode port. The
historical Python implementation at the baseline revision was the behavioral
specification through G6.

Baseline revision: `e7a9a87e8e89d314f51c623de3e43527c6ae82b9`.

The target is a zero-third-party-dependency Go executable. Production Go files
stay in one flat `main` package at the repository root, matching nanocode's
small single-application design. Frozen captures and the final parity report
preserve the source evidence after the Python runtime is removed in B-011.
