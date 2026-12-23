# 0025: Practice mode and injected faults

**Status:** accepted

## Problem

Recovery code runs on the worst day and is tried the least. Unit tests cover
it, but nobody could *see* a full disk or a killed backup in the UI, or try the
API against a store that misbehaves. And test data and damage needed a terminal.

## Decisions

### One switch: `doppel serve -practice`
Without it, the server refuses test data jobs, damage and faults. A normal
server has nothing that breaks things.

### Only on test data
A practice store holds at least one snapshot, and every snapshot in it is of a
folder with the marker file that `doppel testdata` leaves. The server checks
this, not the page. An empty store doesn't count: what goes in isn't known yet.

### Two kinds of trouble
| | At rest: `damage` | While running: `/v1/stores/{store}/faults` |
|---|---|---|
| What | one byte on disk changes | an operation fails, is slow, or kills doppel |
| Shows | verify, recovery, healing | error handling, retries, crash safety |

### Named points, not a fake disk
The code calls `faults.Hit(point, path)` before six operations: append, fsync
and read of the log, reading a source file, saving a snapshot, saving the index.
A rule says what happens there, after how many operations, how often, and in
which folders. With nothing armed, a call is one atomic load: 1.4 ns, beside
operations that take microseconds.

Not chosen:
- **A fake file system** behind an interface. It can simulate more, for
  example losing unsynced pages, but every file call would have to go through it.
- **FUSE, dm-flakey or Toxiproxy.** They test the real kernel path, but need
  Linux, root or another process. Good for a test lab, not for a laptop.
- **Build tags.** Code that is only in the test build isn't the code that ships.

### Kill means kill
`kill` exits without running any deferred call. It is the only honest way to see
what is left on disk. It shows a process crash, not a power cut: the kernel
still writes its pages.

## What it found

After a failed write, the log refuses more until it is opened again. The shared
store stayed open for 20 seconds after an API request, so a new backup in that
time would have got the broken one and failed too. Now it is reopened as soon
as nobody else uses it.

## Tests

Each fault runs through the real server: the job must report it, the next job
must succeed, and verify must be clean.
