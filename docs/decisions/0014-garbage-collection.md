# 0014: Mark-and-sweep GC with crash-safe compaction; one process per store

*The stop-the-world pass is replaced by [ADR 0022](0022-concurrent-gc.md).*

**Status:** accepted (`internal/store/gc.go`, `snapshot.LiveSet`, `doppel forget/gc`)

## Problem
Snapshots could be created but never removed, and the log only grew: orphan
copies (3.1% on the Mac), chunks of deleted files, chunks of interrupted
runs. Deleting data in a dedupe store is the dangerous half: one chunk can be
shared by thousands of files across many snapshots, and deleting one that's
still needed loses data silently.

## Decision

### 1. Mark and sweep, not reference counts
**Mark:** read every snapshot's manifest and collect every fingerprint it
needs, including the manifest's own chunks (`snapshot.LiveSet`). If any
snapshot can't be read completely, GC stops: a partial mark would delete live
data.
**Sweep:** a record is live if its fingerprint is marked *and* the index
points at that exact record. Everything else (unreferenced chunks, orphan
copies) is garbage.

Rejected: reference counts on every chunk. Every ingest and forget would
update counts for millions of chunks, and every crash between "data written"
and "count updated" would need its own recovery. Restic and Borg use
mark-and-sweep pruning for the same reason. The cost: GC reads all manifests
each time (6–9 ms for the Go tree; ~1–2 s for a 196 MiB manifest).

### 2. Compaction by segment, with a threshold
Segments are append-only, so space comes back only by rewriting: copy a
segment's live records to the end of the log, then delete the whole file. A
segment is chosen when at least `-min-garbage` (default 20%) of its bytes are
garbage. Below that, the copying costs more writes than it frees.

### 3. Seal the active segment when it is worth compacting
GC measures the active segment too, and seals it if it is chosen. A pass that
chooses nothing writes nothing.
 Found by the end-to-end test: with
256 MiB segments, a small store lives entirely in the active segment, which
GC then never touched, so nothing was ever freed.

### 4. Crash-safe order
0. seal the active segment, if it was chosen
1. copy live records out of the chosen segments
2. fsync the copies
3. repoint the index (compare-and-swap); drop entries for unmarked chunks
4. write a checkpoint
5. delete the old segment files, fsync the directory

Before step 4 the old segments still exist and the checkpoint still points at
them, so a crash just leaves extra copies (orphans for the next GC). After step
4 the old segments hold only garbage. **The index never points at data that
isn't on disk.** Tested by injecting a crash after steps 1, 3 and 4.

### 5. One process per store (`flock`)
`store.Open` takes an exclusive lock on `store/lock`. Without it, GC racing an
ingest could drop a chunk the ingest had just deduplicated against, and the
new snapshot would point at deleted data. The kernel releases the lock when the
process dies, even after kill -9. (Also closes ADR 0009's "no lock" gap.)

Rejected for now: letting GC and ingest run concurrently. That needs
generations or a grace period, e.g. never delete chunks written after the
mark started. A later step.

### 6. `verify` checks the invariants that matter
Every record intact (CRC + re-hash); every snapshot's manifest readable and
every chunk it needs indexed at an existing record. Records nothing points to
are reported as garbage, not damage: until GC runs, they are normal.

## Results (Go source copy, cloud VM)
Snapshot 1: 10,703 files. Then `cmd/compile` and `net` were deleted and every
file under `runtime` changed. Snapshot 2: 9,589 files, 2.7 MiB new.
`forget -keep-last 1`, then `gc`:

| | Before | After |
| --- | ---: | ---: |
| Log on disk | 108 MB | 87 MB |
| Live / garbage | 86.2 MiB / 21.7 MiB (20.1%) | 86.2 MiB / 0 |
| GC time | | 428 ms (mark 6 ms) |
| verify | | 0 bad, 0 missing, 0 garbage |

Restore of snapshot 2: `diff -r` identical. A second GC: nothing to do.

**Write amplification: 86.2 MiB copied to free 21.7 MiB, about 4 bytes
written per byte freed.** All the data was in one large segment that was only
20% garbage. Smaller segments concentrate garbage (data deleted together was
usually written together), so fewer live bytes get copied; the price is more
files and more frequent rotation. This is the same trade-off as LSM-tree
compaction and SSD garbage collection, and the threshold is the main control.

## Results: the Documents store on the Mac (23 Dec 2026)
3 identical snapshots, 86 segments, 21.4 GiB, default 20% threshold:

| | Before | After first GC |
| --- | ---: | ---: |
| Garbage | 598.1 MiB (2.7%) | 484.5 MiB (2.2%) |
| Garbage records | 34,527 | 28,513 |
| Segments compacted | | 2 of 86 |
| Copied / freed | | 398.3 / 113.7 MiB (3.5 : 1) |
| GC time | | 6.9 s (mark 1.1 s) |

- All of it is orphans: 34,527 is exactly the 3,535 + 30,992 counted by the
  two ingests (ADR 0010), and no index entries were dropped.
- **Orphans are spread thin**, so 84 segments stayed under the threshold.
  Compacting a segment with garbage share g copies (1-g)/g bytes per byte
  freed: 4 at 20%, 19 at 5%. Freeing the last 484.5 MiB would copy up to
  20.8 GiB, about 44 : 1. The threshold is right to refuse.
- **Consequence:** GC is the wrong tool for orphans. Decision 6 of ADR 0010
  ("leave them for GC") assumed GC would get them back cheaply. It doesn't:
  prevent them at write time with an in-flight table.
- `verify` read all 21 GiB in 17.7 s: 86 large files, against 5+ minutes to
  open 966,832 small ones (ADR 0011). Some of it may have come from the page
  cache, since GC had just scanned the same files.
- Fixed after this run: a GC with nothing to do still sealed a segment and
  wrote a checkpoint; a GC that did work checkpointed again on Close; and
  verify said "run doppel gc" for garbage GC had just declined to collect.

## Known limits
- GC and ingest can't run at the same time (the lock makes the second one wait
  for nothing: it fails fast with "in use").
- Mark holds every live fingerprint in memory (~100 B each).
- Chunks of an interrupted ingest (no snapshot yet) are garbage to GC. Run the
  ingest to completion before GC, or they must be written again.
- Segment size is fixed at 256 MiB; per-store tuning not yet exposed.

## Interview angle
"Mark-and-sweep instead of refcounts: the mark reads every snapshot and aborts
if one is unreadable, because a partial mark deletes live data. Compaction
copies live records out, fsyncs, repoints the index, checkpoints, and only
then deletes files, so a crash at any step leaves extra copies, never missing
ones. I tested it by crashing after each step. The lock exists because GC
racing an ingest could delete a chunk the ingest just deduped against. And
freeing 21.7 MiB cost 86 MiB of copying: write amplification, the core
trade-off of every log-structured store."
