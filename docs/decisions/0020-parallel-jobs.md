# 0020: Jobs share one open store and run in parallel

**Status:** accepted (`internal/shared`, `jobs.dispatch`). Replaces "one queue
per store" in ADR 0016, section 3.

## Problem
Jobs on one store ran strictly one after another, because each job opened and
locked the store for itself. A 100-file backup queued behind a big one waited
for all of it. An HTTP API needs the same thing solved: many requests at once
on one store.

## Decision

### 1. One open store per folder, borrowed
Jobs and requests borrow the store from `shared.Stores`; the last one to give
it back closes it. The file lock stays as it was: it keeps *other processes*
out. Commands in a terminal still open their own store.

### 2. Together or alone
Backups, restores and API requests use a store together. Garbage collection and
verify get it alone: GC because it moves and deletes data, verify because a
half-finished backup would look like garbage or missing chunks.

### 3. In order of arrival
A waiting GC blocks everything queued after it. With "backups may always join",
a steady stream of backups would keep GC out forever. The rule is in two
places: the job queue (so the UI can say what a job waits for) and the lock in
`shared` (for API requests). `sync.RWMutex` can't be given up while waiting,
which a canceled job must do, so the lock is our own, about 60 lines.

### 4. One worker limit for all jobs
Each job starts one worker per CPU. A slot is needed to work on a file, and
there is one per CPU in total. Slots are handed out in order, so each job gets
an equal share. At most 4 jobs per store, because each holds its file list in
memory.

### 5. Paths can conflict too
A restore into a folder that is being backed up would put half-restored files
into the backup. Such pairs run one after the other, also across stores.

## Measured (cloud VM, 2 cores)
3 GB backup, and a 20 MB one queued right after it:

| | big | small |
|---|---|---|
| one after another | 8.6-8.8 s | 8.7-9.0 s |
| in parallel | 7.9-8.0 s | **0.5-0.6 s** |

Total throughput hardly changes, as expected: one job already used every core.

## Known limits
- GC still stops all other work on its store. Planned: mark chunks as
  prunable, then claimed, so that backups can go on during a GC and rescue a
  chunk that is not claimed yet.
- The checkpoint is written when the last user leaves. With jobs overlapping
  for hours, a crash means replaying more of the log (slower, never wrong).
- A single huge file is still one worker's work.

## Interview angle
"Parallel jobs didn't raise throughput, and I didn't expect them to: one job
already used every core. What improved was the wait of small jobs behind big
ones, from 9 seconds to 0.6."
