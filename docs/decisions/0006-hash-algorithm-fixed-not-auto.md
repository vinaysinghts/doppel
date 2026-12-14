# 0006: Hash algorithm is fixed by configuration, never auto-detected

**Status:** proposed (Week 2); BLAKE3 benchmark pending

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

## Next
- Add `hashing.NewBlake3Hasher()` behind `-hash blake3` (needs `go get` on a
  machine with network access).
- Benchmark both on the real Downloads folder at 1 and 8 workers; record here.
- Rename the JSON field `sha256` to `hash` and add `algorithm`.
