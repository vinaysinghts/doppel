# 0009: Chunk data in an append-only segment log; ack only after fsync

**Status:** accepted (storage engine, step 1: `internal/segment`)

## Problem
Release 2 stores chunks (FastCDC 4/16/128, ADR 0007). Two kinds of state:
- **data**: chunk bytes, written once, never changed, large;
- **metadata**: fingerprint → location, refcounts, file manifests; small,
  changes constantly.

They have opposite needs, so they get separate structures. This ADR covers
the data half; the index (metadata) comes next and points into it.

## Decision

### 1. Append-only segment files
Chunks go into `seg-00000001.log`, `seg-00000002.log`, ... A record is never
overwritten. When the active segment would pass 256 MiB, it is fsynced
(sealed) and the next one is started.

Why: appends are sequential I/O, the fastest pattern on any disk; a crash can
only damage the end of the last file; and nothing is ever half-overwritten.
The cost: deleted chunks leave holes, so space comes back only when a
garbage collector copies live records into new segments (a later step).

Rejected: one file per chunk (millions of inodes, a create and directory
fsync per chunk); updating in place (a crash mid-write corrupts old data).

### 2. Record format
`magic(4) | length(4) | CRC32C(4) | fingerprint(32) | data` (44-byte header).
The CRC covers length, fingerprint and data, so a torn write, a bit flip or a
corrupted length is caught. CRC32C (Castagnoli) is hardware-accelerated on
amd64 and arm64. A length over 64 MiB counts as corruption, not an
instruction to allocate 4 GiB. The fingerprint is stored so the index can be
rebuilt from the data alone (`Log.Scan`).

### 3. Durability rules
- `Append` = the bytes are in the page cache. A power cut loses them.
- `Put` returns only after an fsync covers the record. That's the ack.
- A new segment's **directory** is fsynced when the file is created: an
  fsynced file whose name isn't on disk is lost after a crash.
- **Data before pointer**: the index entry is written only after `Put`
  returns. A crash in between leaves an orphan chunk (wasted space, cleaned by
  GC), never an index entry pointing at nothing.
- On macOS, Go's `File.Sync` uses `F_FULLFSYNC`; plain `fsync` there doesn't
  flush the drive's own cache.
- **A failed fsync is fatal** for this Log: every later call returns the
  error until reopen. After a failed fsync, Linux may drop the dirty pages and
  a retried fsync can report success without writing them (PostgreSQL's
  "fsyncgate", 2018). Reopening recovers from what's actually on disk.

### 4. Group commit
Concurrent `Put`s share fsyncs, leader/follower style: callers queue on one
mutex; the one holding it fsyncs everything written so far, and the callers
behind it find their record already covered and return without an fsync.
Appends continue while the leader waits on the disk. No timer, no batching
goroutine: under low load each Put gets its own fsync with no added wait.

### 5. Recovery
*Replaced by [ADR 0024](0024-recovery-skips-damage.md): chunks don't depend on
their order, so valid records after damage are now kept.*

Only the last segment can have a torn tail (each segment is fsynced before the
next exists). Open scans it, keeps valid records up to the first bad one, and
truncates the rest.

A bad record followed by valid ones isn't a crash: it's corruption in the
middle (bit rot, a bad disk, a bug). Following RocksDB's default
(point-in-time recovery: stop at the first inconsistency), Open still
truncates there, but first saves the cut bytes to `seg-N.log.dropped-OFFSET`
and reports `ValidAfterCut`, so it's never silent and nothing is destroyed
unexplained. `Options.Strict` refuses to open instead (RocksDB's absolute
consistency mode).

Why not skip the bad record and keep going? Records written but not yet
fsynced can reach the disk out of order: a later record's page lands, an
earlier one doesn't. Those later records were never acknowledged, so keeping
them would bring back writes nobody was told succeeded. Stopping at the
first bad record is the consistent point in time.

## Results

### Tests (`internal/segment`, all with -race)
- every single-bit flip and every truncation of a record is detected;
- **every byte position** where a crash could cut the last record recovers to
  exactly the earlier records, and the next write lands where the torn one
  started;
- garbage/zeros after the end are truncated; mid-log corruption is saved and
  reported (default) or refused (Strict);
- 32 writers × 20 Puts on a simulated 2 ms disk: 640 Puts, 33 fsyncs;
- a failed fsync poisons the log even after the "disk" recovers;
- **SIGKILL test**: a child process Puts from 8 goroutines and prints each
  ack; it is killed mid-write, 5 rounds, 300–1100 acks each. Every acked
  record read back intact.

**Surprise:** the SIGKILL rounds always recovered with 0 bytes truncated.
Killing a process can't tear a write: the kernel completes the `write` call
first, and the page cache survives. Torn writes come from **power loss** or
kernel crashes, which is why the every-byte-cut test fakes them directly.
Real power-loss testing needs a VM that can be reset, or Linux `dm-flakey` to
drop unsynced writes: a later step.

### segbench, cloud VM (not the target hardware)
2000 Puts × 16 KiB, every Put waits for fsync:

| writers | fsyncs | Puts/fsync | Puts/s | p50 ms | p99 ms |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 2000 | 1.0 | 4,386 | 0.19 | 0.62 |
| 4 | 798 | 2.5 | 10,890 | 0.38 | 0.78 |
| 16 | 258 | 7.8 | 26,415 | 0.51 | 1.23 |
| 64 | 119 | 16.8 | 34,275 | 1.57 | 3.35 |

Throughput ×7.8 from 1 to 64 writers, but **median latency ×8**: a Put now
waits for the fsync in progress *and* its own batch. Group commit trades
latency for throughput. The VM's fsync is ~0.2 ms; on a Mac with
F_FULLFSYNC it's milliseconds, so expect lower absolute numbers and bigger
batching gains.

### segbench, 18-CPU Mac, internal SSD, F_FULLFSYNC (21 Dec 2026)
4000 Puts × 16 KiB:

| writers | fsyncs | Puts/fsync | Puts/s | MB/s | p50 ms | p99 ms |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 4000 | 1.0 | 327 | 5.4 | 3.00 | 4.15 |
| 4 | 1603 | 2.5 | 806 | 13.2 | 5.92 | 8.07 |
| 16 | 498 | 8.0 | 2,323 | 38.1 | 6.98 | 9.95 |
| 64 | 142 | 28.2 | 6,995 | 114.6 | 8.11 | 19.02 |

- One durable flush costs **~3 ms** on the Mac, ~15× the VM: F_FULLFSYNC makes
  the SSD empty its own cache, which is what makes it honest.
- **Throughput ×21.4** from 1 to 64 writers (VM: ×7.8). Group commit pays off
  more when the flush is expensive.
- The flush cost is **fixed, not per byte**: 1 record per flush took ~3.1 ms,
  28 records (~450 KiB) took ~4.0 ms (0.572 s / 142 flushes).
- 114.6 MB/s is a small fraction of what the SSD can stream: the limit is
  flushes per second (~250), not bandwidth.
- Latency: p50 ×2.7, p99 ×4.6. A Put arriving mid-flush waits for that flush
  to finish, then for its own: about two flush times.
- Still rising at 64 writers (Puts/fsync not levelling off): not saturated.

### Tests on the Mac (21 Dec 2026, -race)
- Group commit test: 640 Puts, 28 fsyncs (22.9 per fsync; VM: 33).
- SIGKILL test, 5 rounds: 300 / 500 / 700 / 900 / 1100 acked; 307 / 506 /
  708 / 907 / 1109 on disk; up to 27 segments; **0 bytes cut every round**,
  same as Linux. A few more records on disk than acked each time: written
  and fsynced, but killed before the ack was printed. That's allowed: an
  ack is a promise of "at least this", never "exactly this". The caller
  retries, and dedupe makes the retry free (same fingerprint).

## Known limits (deliberate, for now)
- Recovery and Scan read a whole segment into memory (≤ 256 MiB).
- No lock against two processes opening the same directory.
- No compression and no GC yet; deleted chunks keep their space.
- Records over 64 MiB rejected (FastCDC max chunk is 128 KiB).

## Interview angle
"Put returns after fsync, and concurrent Puts share the fsync. On my Mac a
durable flush costs about 3 ms whether it carries 16 KiB or 450 KiB, so one
writer gets 327 Puts/s; 64 writers share flushes 28 at a time and get 6,995,
21× more. The price: median latency went from 3 to 8 ms, because group
commit trades latency for throughput. A failed fsync poisons the log because
of fsyncgate. Recovery truncates at the first bad record, but if valid
records follow, it's corruption, not a crash: it saves the bytes and alerts,
and a strict mode refuses to open. My SIGKILL test never produced a torn
write, which taught me that torn writes come from power loss, not process
death."
