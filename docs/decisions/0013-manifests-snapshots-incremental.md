# 0013: Manifests stored as chunks, snapshot file as commit point, skip unchanged files

**Status:** accepted (`internal/manifest`, `internal/snapshot`, `doppel ingest/restore/snapshots`)

## Problem
Chunks were stored, but nothing said which chunks made which file, so nothing
could be restored. And on the user's Mac a re-run of ~/Documents took 5
minutes, 99% of it inside `open()` at ~6 ms per file (ADR 0011), even though
nothing had changed.

## Decision

### 1. A manifest per backup
Every file: path (relative, '/'-separated), mode, size, mtime, ctime, inode
and its ordered chunk fingerprints. Compact binary (varints), **sorted by
path**, end marker, every count bounded on decode.

### 2. The manifest is stored as chunks, in the same store
The manifest stream goes through FastCDC and into the store like file data.
Because it's sorted and deterministic, an unchanged folder produces the same
bytes, so its manifest dedupes. Measured: a second snapshot of an unchanged
tree added **0** chunks; after editing 200 of 10,703 files, **10 of 65**
manifest chunks were new. Same idea as git trees and restic.

Rejected: one manifest file per snapshot (~200 MB for Documents, never
deduped, rewritten in full each run).

### 3. The snapshot file is the commit point
`snapshots/<id>.json`: root, time, counts, chunking, and the manifest's chunk
list. Order: file data durable → manifest chunks durable → snapshot file
(temp, fsync, rename, fsync dir). A crash before the last step leaves no
snapshot, only chunks for GC; after it, a complete one. Ctrl-C saves no
snapshot; a re-run finishes the job using dedupe.

### 4. Incremental: don't open unchanged files
The walk already has each file's size, mtime, ctime and inode without opening
it. If they and the mode match the previous snapshot of the same root, and
every listed chunk is still in the index, the old entry is reused and the
file isn't opened. ctime matters: tools can set mtime back (`cp -p`,
`rsync -t`), but not ctime. `-full` reads everything anyway.

Trade-off: a change that keeps size, mtime, ctime and inode identical would
be missed. On macOS and Linux, any write updates ctime, which programs can't
set, so this takes deliberate tampering with the clock or the disk. Every
backup tool that does incremental scans makes this bet; `-full` is the escape
hatch.

### 5. Restore never trusts the manifest
Each chunk comes through `store.Get` (CRC + re-hash). Each file is written
under a temporary name, size-checked, given its mode and mtime, then renamed:
a half-restored file never appears under its real name. Paths must pass
`filepath.IsLocal`: a manifest path like `../../etc/x` is refused, not
written. Existing files are not overwritten without `-overwrite`.

## Results (Go source copy, 10,703 files, 107.6 MiB, cloud VM)

| Run | Opened | Read | New file chunks | New manifest chunks | Time |
| --- | ---: | ---: | ---: | ---: | ---: |
| First | 10,703 | 107.6 MiB | 14,362 | 65 | 1.4 s |
| Unchanged | **0** | 0 | 0 | **0** | <0.1 s + open |
| 200 files edited | 200 | 1.5 MiB | 200 | 10 | 39 ms |

Restore of 10,703 files: 395 ms, `diff -r` identical.
On ~/Documents this should turn the 5-minute re-run into roughly the walk
time. To be measured on the Mac.

## Results: ~/Documents on the Mac (22 Dec 2026)

| Run | Files | Opened | Read time | New chunks | Manifest |
| --- | ---: | ---: | ---: | ---: | --- |
| First with snapshots (old store, no snapshot yet) | 966,832 | 966,832 | 5m17.7s | 10,389 (all manifest) | 196.0 MiB, 10,428 chunks |
| Unchanged | 966,832 | **0** | **0 s** | **0** | same 10,428 chunks, all deduped |

- 966,832 files now vs 947,527 before: the 19,305 empty files are part of a
  backup.
- The manifest costs ~213 bytes per file (path, metadata, ~2.6 fingerprints).
- The re-run's report said `took=0s`, which only covered reading files: the
  real cost moved to the walk and loading the 196 MiB previous manifest,
  and the report didn't show them. Fixed: the report and the finish log now
  give total wall time split into open store, load previous snapshot, walk,
  read files, write snapshot, checkpoint.
- Live heap peaked at 1.13 GiB on the first run (entry list + walk + index):
  the streaming merge in Known limits is now worth doing.
- `restore -only SOMEFOLDER/` matched nothing (a placeholder) and reported
  "restored 0 of 0" as success. Fixed: no match is an error that lists the
  top-level names in the snapshot.
- Read-only commands (restore, verify, stats) rewrote the checkpoint on exit
  (286 ms). Fixed: Close checkpoints only when the store changed.

## Known limits
- Symlinks, empty directories, owners, xattrs and ACLs are not recorded yet.
- Extra hardlink paths are not recorded (the walk keeps one path per inode);
  restore gives one copy. Reported in the ingest output.
- The previous manifest and the new entry list are held in memory (~100 B +
  32 B per chunk per file). A streaming merge of two sorted lists would cap it.
- No refcounts or GC: deleting a snapshot doesn't free chunks yet.

## Interview angle
"A file is a list of chunk fingerprints; a backup is a sorted manifest of
those, and the manifest is itself chunked and deduped, so an unchanged
folder's second snapshot costs zero new chunks. The snapshot file is the
commit point. Incremental scans compare size, mtime, ctime and inode from the
walk; ctime because tools can fake mtime. That turned a re-run dominated by
6 ms opens into one that opens nothing. Restore treats the manifest as
untrusted input: every chunk re-hashed, every path checked with IsLocal."
