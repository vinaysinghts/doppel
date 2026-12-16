# 0007: FastCDC content-defined chunking

**Status:** accepted (Week 2); default sizes to change to 4/16/128 KiB (below)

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

**Downloads folder** (16 Dec 2026; 10,673 files, 201.4 GiB, 18 workers, BLAKE3,
warm cache; ~17-19 s per run, ~12 GB/s, so chunking costs nothing extra).
Whole-file dedupe: 7,480 unique files, 149.8 GiB stored, **25.6% saved**.

| Mode | Actual avg chunk | Unique chunks | Stored | Saved |
| --- | --- | --- | --- | --- |
| fixed 64 KiB | 63.9 KiB | 2.07 M | 126.2 GiB | 37.3% |
| fixed 85 KiB | 84.7 KiB | 1.58 M | 127.3 GiB | 36.8% |
| FastCDC 16/64/256 | 85.0 KiB | 1.75 M | 131.1 GiB | 34.9% |
| fixed 22 KiB | 22.0 KiB | 5.90 M | 123.7 GiB | 38.6% |
| **FastCDC 4/16/128** | 22.0 KiB | **5.55 M** | **107.4 GiB** | **46.7%** |

What the data says:
1. **The configured average is nominal.** Actual averages ran ~1.33x the
   target (85 vs 64 KiB, 22 vs 16 KiB): the cut search starts after `min`
   (= avg/4) and still needs about one average to find a boundary. Compare
   modes at equal *actual* averages, never equal settings.
2. **At ~22 KiB, FastCDC wins on both axes:** 16.3 GiB less stored than fixed
   (46.7% vs 38.6%) with 6% fewer index entries. 42 GiB more saved than
   whole-file dedupe.
3. **At ~85 KiB, fixed wins by 1.9 points.** Unexplained so far (below).
4. **Smaller chunks save much more but cost index entries:** 5.55 M vs 1.75 M
   unique chunks. At ~48 bytes per index entry, ~270 MB vs ~85 MB of index
   for this folder. Worth it on disk; matters if the index must fit in RAM.

**Investigating "fixed wins at 85 KiB": hypotheses so far**
- *Prediction "FastCDC wins slightly at equal size":* half wrong (true at
  22 KiB, false at 85 KiB).
- *Hypothesis "in-place edits hurt variable-size chunks" (an edit lands in a
  larger-than-average chunk):* **rejected.** 64 MiB file, 50 in-place edits of
  100 bytes: FastCDC 16/64/256 stored 3.59 MiB new vs fixed 85 KiB 4.07 MiB;
  edited chunks averaged 78 KiB. Normalized chunking keeps sizes tight. Same
  run, 50 inserts: fixed 58.4 MiB new, FastCDC 4.1 MiB (shift resistance
  confirmed).
- *Open:* the difference is 3.8 GiB in 201 GiB; it is likely concentrated in a
  few file types. Next step: break savings down by file extension.

## Decision update
For the Release 2 chunk store, use **FastCDC 4/16/128 KiB** (~22 KiB actual):
highest savings measured, fewer chunks than fixed at the same size, and
resistant to inserts. The index-size cost (~48 bytes per unique chunk) is an
input to the storage-engine ADR. `DefaultParams` stays 16/64/256 for now,
because changing it changes `TestGolden`; switch it when the store is built.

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
