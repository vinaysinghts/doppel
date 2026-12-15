# 0006: Hash algorithm is fixed by configuration, never auto-detected

**Status:** accepted (Week 2); BLAKE3 implemented, real-folder benchmark pending

## Problem
SHA-256 uses hardware instructions on most current CPUs (measured ~2.5 GB/s per
core on an Apple Silicon Mac, ~1.5 GB/s on the dev container's Xeon). BLAKE3 is
faster in software and can parallelise inside one file, but as far as we know
the common Go BLAKE3 packages only have SIMD code for x86, so on arm64 it may be
slower than hardware SHA-256. Should the tool pick per machine?

## Options
1. Auto-detect from CPU features.
2. Auto-select by a short benchmark at startup.
3. Fixed default (SHA-256), with a `-hash` flag to choose explicitly.

## Decision
Option 3. Fingerprints are data, not an implementation detail:
- In Release 2 they are stored in the chunk index. If two machines picked
  different algorithms, the same chunk would get two IDs and dedupe across
  them would silently fail. The algorithm must be fixed per store and recorded
  with it, the way Git records its object format and ZFS a dataset's checksum.
- Even for the CLI, JSON from two machines must be comparable.

If a CLI-only `auto` mode is ever added, it should measure (option 2), not
guess from CPU flags (option 1), and must print which algorithm it chose.

## Implementation
- `hashing.New(algo)` picks the `hash.Hash` (`crypto/sha256` or
  `lukechampine.com/blake3`, 32-byte unkeyed). Buffer reuse, change detection
  and cancellation are shared, since both satisfy the same interface.
- `-hash sha256|blake3`, default `sha256`, validated once before any work.
- JSON: per-group field renamed `sha256` → `hash`; top-level `algorithm`
  says which. Text summary prints `hash <algo>`.
- Tests: official BLAKE3 vectors, unknown-name error, and a guard that the two
  algorithms really produce different digests.

## Results
Pending: `go test -run x -bench Algorithms ./internal/hashing`, then the real
Downloads folder at 1 and 8 workers for each algorithm (second of two runs,
warm cache). Prediction: on Apple Silicon, BLAKE3 at or below SHA-256.

| Algorithm | 1 worker | 8 workers | Benchmark (8 MiB) |
| --- | --- | --- | --- |
| sha256 | | | |
| blake3 | | | |
