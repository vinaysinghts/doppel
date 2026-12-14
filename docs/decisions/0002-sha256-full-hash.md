# 0002: SHA-256 of full contents as the identity check

**Status:** accepted for Week 1; revisit in Week 2

## Problem
After the size filter, decide whether two same-size files are identical.

## Options
| Option | Pros | Cons |
| --- | --- | --- |
| Byte-by-byte compare | Exact, no hashing | Pairwise: n files in a group need up to n² comparisons |
| Non-cryptographic hash (xxHash) | Very fast | Collisions possible; external dependency |
| SHA-256 | Standard library, collision risk negligible, CPU-accelerated | Slower than xxHash/BLAKE3 |
| BLAKE3 | Faster than SHA-256, cryptographic | External dependency |

## Decision
SHA-256 via `crypto/sha256`: stdlib only, and each file is read once regardless
of group size (linear, not pairwise).

## Consequences
- The same fingerprint can later identify chunks in the Release 2 dedupe store,
  where collision resistance matters more.
- Hashing is likely I/O-bound on phones, so hash speed may not matter. **Prove it**
  in Week 2 by benchmarking SHA-256 vs BLAKE3 on the same files.

## Interview angle
"I picked a hash by its failure mode: a false duplicate means deleting a user's
photo, so collision resistance outranked raw speed until benchmarks said otherwise."
