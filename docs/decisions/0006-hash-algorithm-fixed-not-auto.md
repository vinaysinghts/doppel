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

## Results (16 Dec 2026)

Downloads folder, 10,630 files, 122.4 GiB (131.4 GB) hashed, 18-CPU Apple
Silicon Mac, warm page cache, same session for both algorithms.

| Workers | SHA-256 | BLAKE3 | BLAKE3 vs SHA-256 |
| --- | --- | --- | --- |
| 1 | 51.5 s (2.56 GB/s) | 24.0 s (5.48 GB/s) | 2.14x faster |
| 2 | 27.0 s (4.89 GB/s) | 13.7 s (9.59 GB/s) | 1.96x faster |
| 8 | 9.95 s (13.26 GB/s) | 9.63 s (13.72 GB/s) | 1.03x (same ceiling) |

**The prediction was wrong.** We expected BLAKE3 to tie or lose on Apple
Silicon, because Go's SHA-256 uses the ARMv8 SHA instructions and we believed
the Go BLAKE3 packages had SIMD code only for x86. With one worker BLAKE3 was
2.1x faster.

**What it confirms:** both algorithms flatten at ~13-14 GB/s from 8 workers.
The ceiling is the data path (copying from the page cache), not hashing,
which supports the explanation in ADR 0004.

**Open: why is one BLAKE3 worker 5.5 GB/s?** Two hypotheses:
1. The package has fast arm64 (NEON) code in the version we pulled.
2. The package hashes large inputs on several goroutines internally (BLAKE3's
   tree structure allows it), so "1 worker" uses more than one core.

Checks: `go list -m lukechampine.com/blake3` (version); look for `*arm64*.s`
files in the module cache; and `/usr/bin/time -l` on a 1-worker run
(user CPU time well above wall time means hidden parallelism).

## Decision so far
- **CLI default stays SHA-256** until the open question is answered. If (2) is
  true, the per-core advantage is smaller than 2x, and a 1-worker run isn't
  using 1 core.
- **For the Release 2 chunk store, BLAKE3 is the leading candidate.** The
  algorithm is fixed per store (above), and the target servers are small (the
  Oracle free tier has 2 Arm cores), exactly where the hash is the bottleneck
  and BLAKE3's 2x matters. Decide in the weeks 3-4 storage-engine ADR.
