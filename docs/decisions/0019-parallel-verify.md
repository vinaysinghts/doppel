# 0019: Verify that is parallel and does not stop at damage

**Status:** accepted (`cmd/doppel/verify.go`, `segment.CheckSegment`)

## Problem
Verifying 134.5 GB took 97 s on an 18-core Mac, about 1.4 GB/s, while hashing
files on the same machine reaches 12.7 GB/s. Reading the code to find out why
turned up two correctness bugs that mattered more:

1. **It stopped at the first damaged record.** The scan returned an error, so
   the rest of the store was never checked, and no damage count was recorded.
   The `BackupDamaged` alert (ADR 0017) could not fire in the case it is for.
2. **It passed on a store that isn't there.** Opening creates a store if none
   exists, so a typo or an unplugged disk gave "0 bad", exit 0, and left an
   empty store behind. `stats` and `gc` did the same.

And for speed: one goroutine, and every record was read from disk twice, once
by the scan and once again to hash it.

## Decision

### Correctness
- `CheckSegment` reports a damaged range and goes on at the next valid record.
  It first tries the position the record's length points at. Searching byte by
  byte comes second, because chunk data can hold valid records of its own: a
  backup of a doppel store does.
- `verify`, `stats` and `gc` refuse a folder without a store.
- The final result is logged even when a snapshot can't be read.

### Speed
- **Read once:** the bytes that pass the checksum are the bytes hashed.
- **One segment per job on `pool.Run`.** Segments are independent files of up
  to 256 MiB: big enough that handing out work costs nothing, small enough
  that workers finish together.
- **Stream each segment through a 1 MiB window.** Loading whole segments
  would take 256 MiB per worker, 4.5 GiB with 18.
- Intact records are remembered as one sorted list of offsets per segment
  (8 bytes each), replacing a map of locations.

### Smaller index entry
`segment.Location` was 24 bytes, 8 of them alignment padding, because an
8-byte field sat between two 4-byte ones. With the 8-byte field first it is 16.
The format on disk doesn't change. A test pins the size.

## Measured (cloud VM, 2 cores, 4 GiB store in the page cache)

| | Time | Peak memory |
|---|---|---|
| before | 6.7-7.6 s | about 1,060 MiB |
| after, 1 worker | 3.7-4.0 s | 229 MiB |
| after, 2 workers | 2.5-2.7 s | 229 MiB |

On an 18-core Mac with 134.5 GB in 502 segments: **97.3 s before, 14.2 s
after**. Reading and hashing took 10.2 s of that (12.3 GiB/s, the same speed
as hashing plain files there). The other 4.0 s is the snapshot check, the part
that is still sequential: once 4% of the time, now 28%.

Reading once gave more than the second core did. Index for 6,970,704 chunks:
543 MiB before, 476 MiB after (81.8 and 71.7 bytes per entry).

## Known limits
- One segment is checked by one worker, so a store with a single segment gains
  nothing from more cores.
- If a record's length or header is damaged and its data holds valid records,
  those may be counted as extra garbage. Real records are never missed.
- The second step (which chunks do the snapshots need?) is still sequential.
- It lists missing chunks as a number, not yet as file names.

## Interview angle
"I went to make verify faster and found it could miss damage. I fixed that
first, with a test that flips a byte. Then I measured my assumption: I had
blamed the single thread, but the bigger win was that it read everything
twice."
