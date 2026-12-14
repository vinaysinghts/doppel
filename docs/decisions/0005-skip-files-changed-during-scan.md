# 0005: Skip files that change during the scan

**Status:** accepted (Week 2)

## Problem
The walk records a file's size; hashing happens seconds or minutes later. If
the file is edited in between, or while it is being read, its hash describes
neither the old file nor the new one. Grouping on that hash can report a false
duplicate, and a future delete feature could act on it.

## Options
| Option | Pros | Cons |
| --- | --- | --- |
| Ignore it | Simple | Silent wrong answers |
| Filesystem snapshot (APFS, ZFS/Btrfs, Windows VSS) | Perfect point-in-time consistency | Needs privileges, different API per OS, heavy for a CLI |
| Lock files while hashing | Prevents changes | Advisory on Unix (other programs ignore it), blocks the user |
| **Record state, verify after reading, skip on mismatch** | Cheap, portable, honest | Detects changes, doesn't prevent them; can't recover the file's true hash |

## Decision
Optimistic concurrency. The walk records a `scan.State` (size, mtime, and on
Linux/macOS ctime and inode). The hasher, through the **open file handle**
(fstat, not the path):
1. compares the state at open with the walk-time state (changed in between?);
2. after reading, compares the state again and checks bytes read == size at
   open (changed while reading?).

Any mismatch returns `scan.ErrChanged`; the file is left out of every group and
listed as "changed during scan", not as an error.

ctime is compared because mtime can be restored by tools (`cp -p`, `rsync -t`)
and programs cannot set ctime. Inode catches a file replaced by rename
(e.g. editors that save via a temp file).

## Results
- Real demo: three 763 MiB copies, one appended to mid-scan: it was skipped and
  the other two were reported as a pair.
- Cost: two `fstat` calls and two allocations per file. Same 2-core machine,
  1,000 x 64 KiB files: no change at 1 worker; 5-9% slower at 4 workers. On real
  files (MB to GB) the overhead is negligible next to reading the data.

## Consequences
- A file being written continuously (a growing log, a download in progress) is
  always skipped. Correct, since it has no stable content to compare.
- Not detected: a same-size rewrite within one timestamp tick that also leaves
  ctime unchanged. ctime makes this practically impossible on Linux and macOS;
  on Windows only size and mtime are compared.
- Rule for a future delete feature: **re-verify immediately before deleting**,
  because the file can change between the scan and the delete.

## Interview angle
"I treated the scan like an optimistic transaction: record a version (size,
mtime, ctime, inode) when I first see the file, re-check it through the same
file descriptor after hashing, and discard the result on conflict. It's the
same idea as an ETag with If-Match, which I use again in the S3 API."
