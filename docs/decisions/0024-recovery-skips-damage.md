# 0024: Recovery skips damage instead of cutting there

**Status:** accepted. Replaces section 5 of
[ADR 0009](0009-segment-log-and-durability.md).

## Problem

While testing the viewer, one flipped byte near the start of the last segment
made recovery cut off everything after it: 2,081 good records. They were saved
in a `.dropped` file that nothing reads. The backup could not be restored.

Looking closer, there were two more gaps:

1. With the index checkpoint also gone, one bad byte in *any* segment made the
   store refuse to open, because the rebuild stopped at the first error.
2. If doppel is killed, its last writes may be only in the page cache. The next
   Open read them back and let the index use them, without an fsync. A power
   cut after that could take them away again.

## Why the old rule was wrong here

ADR 0009 copied RocksDB: stop at the first bad record, because later writes
that were never acknowledged must not come back. That matters when records
depend on order: "set x=1, set x=2". Our records don't. Each one is a chunk
named by its own hash, so a valid record is right whatever happened to its
neighbours. Keeping one too many costs some garbage, and GC removes it.

## Decision

Walk the last segment record by record:

| At a bad record | Meaning | Action |
|---|---|---|
| its length leads to a valid record | the data is damaged | skip this one record |
| it doesn't, but a valid record is found further on | the header is damaged | skip up to that record |
| nothing valid follows, after the checkpoint's position | a write that never finished | cut it off |
| nothing valid follows, before that position | it was complete once: damage | keep the bytes, report it |

- **Following the length comes first.** A backup of a doppel store has records
  inside its chunks. A plain search would take those for the log's own.
- **The length alone proves nothing.** Damaged data, or a file that got its
  full size but not its data, still leads exactly to the end of the file. The
  CRC decides if a record is good; the length only says where the next begins.
- **The checkpoint is the witness.** Everything before its position had been
  fsynced, so a bad record there can't be an unfinished write.
- **Damaged chunks leave the index.** Otherwise the next backup would
  deduplicate against bytes nobody can read. Now it stores a good copy, and
  that repairs older snapshots too, because they name the chunk by its hash.
- **A damaged file gets no new records.** Open starts a new segment, so the
  damage is reported once.
- **Open fsyncs what it found** if the checkpoint doesn't cover it.
- **GC keeps a damaged segment while snapshots still miss chunks.** Those bytes
  may be the last trace of them.

## Measured

100 MiB of test data, one byte flipped in a chunk of a source file:

| | Before | After |
|---|---|---|
| Records lost | all from the damaged one on | 1 of 3,408 |
| Next backup writes | everything lost | 7.8 KiB |
| Old snapshot restores | no | yes, identical, after that backup |

Tests cover 12 kinds of damage, and a fuzz test flips random bytes: each costs
exactly one record.

## Known limits

- Damage in an older segment is found by `verify` or by reading it, not at Open.
  The index keeps pointing at it, so it doesn't heal by itself yet.
- Healing needs the original file. If it is gone, only a second copy of the
  store would help.
