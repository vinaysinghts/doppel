# 0007: FastCDC content-defined chunking

**Status:** accepted (Week 2); real-folder measurement pending

## Problem
Whole-file dedupe (dupfind) only saves space when files are 100% identical. Two
versions of a document or video that differ by a few bytes share almost all of
their content but save nothing. Dedupe must work on pieces of files.

## Options
| Option | Pros | Cons |
| --- | --- | --- |
| Whole-file only | Simplest; already built | Misses every partial overlap |
| Fixed-size chunks | Trivial to cut, ~22 GB/s | Boundary-shift problem: one inserted byte moves every later boundary |
| CDC with a Rabin rolling hash | Classic (LBFS, 2001); boundaries follow content | Rabin is slow: polynomial arithmetic per byte |
| **FastCDC** (Xia et al., USENIX ATC 2016) | Gear hash (shift + lookup + add per byte), skips the min-size prefix, normalized chunking | Slightly more parameters to choose |

## Decision
FastCDC with normalized chunking (level 2), default sizes **16 / 64 / 256 KiB**
(min / average / max).

- **Gear table:** 256 values from splitmix64 with a fixed seed. Never changes.
- **Masks:** the top `log2(avg) ± 2` bits of the hash. In a Gear hash the high
  bits mix the last 64 bytes, so this is a 64-byte content window. (The paper
  spreads mask bits across the word; top bits is a simpler choice with the
  same effect for this hash.)
- **Zero-copy:** `Chunk.Data` points into the splitter's buffer and is valid only
  inside the callback.
- **Read-size independence:** the window is always refilled to `max` before
  cutting, so boundaries don't depend on how the reader delivers bytes.
- **Format freeze:** `TestGolden` pins the Gear table and the exact chunk sizes
  for a fixed input. Changing them would orphan every stored chunk, so it
  needs a new ADR.

Why 64 KiB average: smaller chunks find more overlap but each costs an index
entry. At 64 KiB, 1 TB of data is ~16 million chunks; at 8 KiB it is ~128
million. Revisit with real numbers (`chunkstat -avg 8/16/64`).

## Results

**One-byte insert** (4 MiB random data, 2/8/64 KiB params, `TestInsertOneByte`):

| Where | FastCDC chunks reused | Fixed chunks reused |
| --- | --- | --- |
| at the start | 99.8% | 0.0% |
| in the middle | 99.8% | 49.9% |

**Synthetic tree** (a 1 MiB file, an exact copy, and a copy with 100 bytes
inserted): whole-file 33.3% saved, fixed 43.0%, FastCDC 66.4% (maximum 66.7%).

**Go installation folder** (14,162 files, 241 MiB, mostly unique source code):
whole-file 1.2%, fixed 2.6%, FastCDC 5.3%. Small, but FastCDC doubles fixed.

**Speed** (dev container, one core, chunking only): FastCDC 1.66 GB/s, fixed
22 GB/s. Chunking adds about one SHA-256-worth of CPU per byte, so it should
roughly halve single-worker throughput; parallel workers hide it.

**Pending:** Downloads folder, both modes, and averages of 8 / 16 / 64 KiB.

## Consequences
- Every chunk needs an index entry: memory and metadata now scale with chunk
  count, not file count. This is the input to the weeks 3-4 storage ADR.
- A file's fingerprint is now derived from its ordered chunk fingerprints
  (each byte hashed once). Equal content gives equal chunks, so equal files
  still get equal fingerprints.

## Interview angle
"Fixed blocks lose everything after an insert; I showed 0% reuse vs 99.8%
with FastCDC on the same edit. FastCDC's tricks are a cheap Gear rolling hash,
skipping the minimum-size prefix, and normalized chunking so sizes cluster near
the average. And chunk boundaries are a storage format: I pinned them with a
golden test so they can't change by accident."
