# 0015: In-flight table: one record per new chunk, without waiting

**Status:** accepted (`store.claim`). Replaces decision 6 of ADR 0010.

## Problem
Two workers meeting the same new chunk both missed the index and both wrote
it: 3.1% of new chunks on ~/Documents. ADR 0010 left these orphans to GC, but
GC could reclaim only 113.7 of 598.1 MiB economically (ADR 0014).

## The trap
The obvious fix, "the second worker waits until the first has committed",
deadlocks: A has written X and needs Y, B has written Y and needs X, and
neither commits until its whole file is done. Ordering the locks is not
possible, because chunks turn up in file order.

## Decision
A map of chunks appended but not yet indexed, under **one lock held only for
"look up, else append and register"**.

- Second worker finds the chunk in the map: it takes the *location*, puts it
  in its own pending list, and carries on. **It never waits.**
- Commit fsyncs the log as before. The log is shared, so that fsync also
  covers the other worker's record: it was appended before it was registered.
  Each batch makes everything it depends on durable by itself.
- Commit indexes first and unregisters second; claim checks the index and then
  the map under the lock. So a chunk is always visible in at least one.

No batch waits for another, so there is no cycle to deadlock on.

## Alternatives
| Option | Why not |
| --- | --- |
| One lock held through the fsync | Correct, but only one file commits at a time, so group commit is gone: 327 instead of 6,995 Puts/s on the Mac (ADR 0009) |
| Wait for the owner to commit | Deadlocks, as above; also stuck if the owner fails |
| Wait with a timeout | Hides the deadlock behind random slow files |
| Lock per chunk or sharded locks | More parallel, but appends already go through one log lock, so little to gain yet |

## Results (2-CPU cloud VM, 18 workers, 3 runs each)
| Data | | Orphans | Time |
| --- | --- | ---: | ---: |
| Go source, 10,703 files | before | 156-243 | 0.79-1.44 s |
| | after | **0** | 0.75-0.84 s |
| 3,000 random files x 8 adjacent copies | before | 13,609-14,281 | 0.95-1.35 s |
| | after | **0** | 0.77-0.89 s |

On the duplicate-heavy set the old code wrote about 5.6 copies of each distinct
chunk; now one. With 18 real cores the lock will see
more contention than here: to be measured on the Mac.

Existing orphans stay where they are; this only stops new ones.

## Interview angle
"Workers raced to write the same chunk. Waiting for the owner deadlocks when
two workers need each other's chunks. A global lock works if it covers only
the table, not the fsync. And because the log is shared, the second worker's
own fsync covers the first one's record, so nobody has to wait at all."
