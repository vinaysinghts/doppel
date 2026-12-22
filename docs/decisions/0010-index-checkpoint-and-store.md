# 0010: In-memory index, checkpoint + log replay, dedupe on write

**Status:** accepted (storage engine, step 2: `internal/index`, `internal/store`, `cmd/doppel`)

## Problem
The segment log (ADR 0009) stores chunks, but to dedupe on write we must
answer "is this fingerprint already stored, and where?" for every chunk,
fast. That needs an index: fingerprint → Location. It must survive restarts
and must never point at data that isn't there.

## Decision

### 1. The log is the truth; the index is a cache of it
Every record carries its fingerprint, so the whole index can always be
rebuilt by scanning the log. The index can be lost or damaged and the only
cost is time. This is the same split as a database's write-ahead log and
its tables.

### 2. In-memory hash map, for now
`map[Fingerprint]Location` behind an RWMutex. Simplest thing that works, and
it gives a number to design the next step from (below). Rejected for now:
an on-disk B+tree. Needed once the index outgrows RAM; this step measures
when that is.

### 3. Checkpoint + replay
A checkpoint file saves every entry plus the log **position** it covers.
Open loads it and replays only the records after that position
(`segment.ScanFrom`). No checkpoint, or a damaged one, means a full replay.
A checkpoint that claims more log than exists (`ErrBadPosition`) is ignored.

The checkpoint is written atomically: write `index.ckpt.tmp`, fsync, rename
over `index.ckpt`, fsync the directory. A crash at any point leaves either the
old checkpoint or the new one, never a mix. The file carries a CRC32C and its
entries are sorted (deterministic, and the bulk-load order a B+tree wants).

### 4. Data before pointer
A batch (one file's chunks) appends records, fsyncs once, and only then adds
index entries. Nothing can find a chunk whose data might not survive a crash.

### 5. The checkpoint barrier
Batches hold a shared lock from their first Add to Commit; Checkpoint takes it
exclusively just long enough to read the log end and copy the entries. Without
it, a record appended before the checkpoint position but indexed after the copy
would be in neither the checkpoint nor the replay: **lost from the index**.
Sorting and writing the file happen after the lock is released.

### 6. Concurrent duplicates become orphans (replaced by ADR 0015)
Two workers storing the same new chunk at once both miss the index and both
append. The first to commit wins the index entry; the other record is an
**orphan**, valid data that nothing points at, counted and left for GC. The
alternative, an in-flight table so the second waits for the first, adds a
lock on every chunk. At 0.5% extra writes (below) it isn't worth it yet.

## Results (cloud VM)

**Go source tree (140 MB on disk, 107.6 MiB of file data, 10,692 files):**

| Run | Time | New data | Saved | fsyncs |
| --- | ---: | ---: | ---: | ---: |
| First ingest | 1.97 s | 103.1 MiB | 4.1% | 9,652 |
| Same folder again | 0.16 s | 0 | 100% | 0 |
| Copy with 500 files edited (one line added) | 0.35 s | 2.5 MiB | 97.7% | 498 |

- Editing 500 files produced 498 new chunks: one per file, because FastCDC
  only re-cuts around the change.
- **79 orphans** on the first ingest (0.55% of records): small files with the
  same content stored by two workers at once. Exactly decision 6, seen live.
- Index memory: **~100–135 bytes per entry** (map overhead included; 134 in
  the 1M-entry benchmark). At FastCDC 4/16/128 your 201 GiB Downloads folder
  has 5.55 M unique chunks, so **~745 MB of RAM** for the index. 10 TB would
  need ~60 GB. That's the case for the on-disk B+tree.
- **kill -9 mid-ingest:** reopen found no checkpoint, replayed 15,699
  records in 287 ms, and `doppel verify` found 0 bad records, 0 unindexed.

## Results: ~/Documents on the 18-CPU Mac (21 Dec 2026)

| Run | Files | Read | New data | fsyncs | Orphans | Time | Speed |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 (Ctrl-C) | 242,173 | 8.7 GiB | 8.1 GiB | 44,279 | 3,535 | 2m33s | 61 MB/s |
| 2 (full) | 947,527 | 31.3 GiB | 13.0 GiB | 72,399 | 30,992 | 6m07s | 91 MB/s |

- **Ctrl-C then re-run = resume, for free.** Run 2 re-read run 1's files and
  wrote nothing for them: ingest is idempotent, so no progress file is needed.
- **Real saving for Documents ≈ 33%**: 21.1 GiB stored for 31.3 GiB read.
  Run 2's "58.4%" counts run 1's data as duplicates.
- **Orphans: 3.1% of new chunks in run 2**, against 0.55% on the Go tree.
  Many small identical files sit next to each other in walk order, and a
  batch holds its pending chunks for the whole file plus its fsync, so 18
  workers collide often. The estimate behind decision 6 was wrong for this
  data: an in-flight table (second writer waits for the first) is now worth
  revisiting.
- One fsync per 5.5 files (run 1) and per 13 files (run 2): group commit
  across workers, and files with only duplicate chunks need no fsync.
- Index: 620,926 entries loaded from the checkpoint in 127 ms, 108 bytes each.
  At the end, 1.59 M entries ≈ 165 MiB of RAM.
- macOS `top` showed the process cycling through stuck → sleeping → running:
  "stuck" is uninterruptible wait, mostly inside F_FULLFSYNC.

**Update (23 Dec 2026):** GC on this store could reclaim only 113.7 of
598.1 MiB of orphans economically (ADR 0014). Decision 6 is replaced by the
in-flight table in ADR 0015.

## Known limits
- Whole index in RAM (see the numbers above).
- Checkpoint rewrites every entry each time (fine at millions, not billions).
- No file manifests yet: chunks are stored, but a file can't be restored.
  Next step.
- No refcounts or GC: orphans and deleted data keep their space.

## Interview angle
"The log is the source of truth and the index is a rebuildable cache: a
checkpoint saves it with the log position it covers, and reopening replays
only the tail. Writes follow data-before-pointer: one fsync per file, then
index entries. A checkpoint barrier stops a record from slipping between the
checkpoint and the replay. Concurrent duplicates become orphans, 0.55% on
real data, cheaper than locking every chunk. And I measured ~130 bytes per
entry, which is why the next step is an on-disk B+tree."
