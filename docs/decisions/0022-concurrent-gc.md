# 0022: Garbage collection beside running backups

**Status:** accepted (`store.GC`, `index` flags, `snapshot.NewMarker`).
Replaces the stop-the-world pass of ADR 0014; mark and sweep, thresholds and
crash safety carry over from it.

## Problem
GC had the store to itself. Every backup, restore and API request waited until
it was done.

## Decision

### 1. Two flags per chunk
| Value | Flags | Meaning |
|---|---|---|
| 0 | none | live |
| 1 | prunable | no snapshot used it when GC looked |
| 3 | prunable + claimed | GC is deleting it |

- A backup that needs a **prunable** chunk takes it back by clearing the flag.
- A **claimed** chunk counts as absent: the backup stores a new copy. The cost is
  some space, only for chunks met in the short time between claim and delete.
- 2 alone never occurs. 4, 8 and 16 are free for later flags.

"Check and take back" and "check and claim" are single steps under the index
lock, so exactly one side wins.

### 2. The flags live in spare bits of the length
A record is at most 2^26 bytes, so 27 of the 32 length bits are enough. The
flags cost no memory (a separate field would add 8 bytes per chunk after
padding, about 50 MiB for 7 million chunks). They are never written to disk: a
crash forgets them, and everything is live again.

### 3. Wait only for those who came before
A backup may have found a chunk just *before* it was flagged. It can't rescue
what it doesn't look at again. So after flagging, GC waits for the sessions
open at that moment, then reads the snapshots saved since and unflags their
chunks. Sessions that begin later see the flags, so GC does not wait for them,
however many arrive. PostgreSQL's vacuum has the same rule: a row version may
go when no transaction that could see it is left.

### 4. Claim only where it pays
Only prunable chunks in segments that will be rewritten are claimed. The
others become live again: they stay on disk anyway, so a later backup may as
well use them. (The old GC dropped them from the index.)

### 5. Garbage is counted from the index
Segment size minus the bytes the index uses is garbage. The old GC read the
whole log to find that out. Before a segment is deleted, the number of records
copied out of it must equal the number the index uses there.

### 6. Checkpoints don't stop writers
A checkpoint used to wait for every open batch and block new ones; one batch
can be a huge file. Now it covers the log only up to the start of the oldest
open batch. The rest is replayed on the next open, which is harmless to repeat.

### 7. Restores take their chunks too
Found by the stress test, not by thinking: a snapshot can be saved *and*
forgotten during one GC, while a restore of it is starting. GC never sees it.
So a restore, like a backup, takes back every chunk before it writes anything.
If it is too late, it fails cleanly with nothing written.

## How it is tested
- `TestBackupThatLookedBeforeTheFlag` replays the data loss of point 3 twice:
  without the wait the chunk is lost, with it the chunk survives.
- `TestClaimedChunkIsStoredAgain` crashes GC at each later step.
- `TestEverythingAtOnce`: random backups, restores, forgets and GCs together
  on tiny segments. 120 rounds passed under the race detector after the fix in
  point 7; before it, 3 of 60 failed.

## Measured (cloud VM, 2 cores, 4 GB store, a quarter of it garbage)
| | before | after |
|---|---|---|
| dry run | 3.2-3.4 s | 0.4 s |
| GC | 4.7 s | 1.8 s |
| 20 MB backup queued right after GC | 5.0 s | **0.5 s** |

## Known limits
- GC waits as long as the longest backup that was running when it started. New
  work goes on, but nothing is freed until then.
- Marking holds every needed fingerprint in memory.
- Live data of all chosen segments is copied before any is deleted, so GC
  needs that much free space.
- Verify still runs alone.

## Interview angle
"GC flags chunks as prunable, and backups can take them back atomically. The
subtle case is a backup that looked just before the flag. So GC waits for the
backups that were running at that moment, never for later ones, and re-checks.
I proved the test works by turning the wait off and watching it lose data."
