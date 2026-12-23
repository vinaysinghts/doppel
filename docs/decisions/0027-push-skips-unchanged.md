# 0027: push lets the server compare

**Status:** accepted

## Problem

A second `push` of 966,832 files (31.3 GiB) sent no data and still took 6
minutes: it read every file, and asked about its chunks in 952,327 requests. A
local backup skips unchanged files by comparing their metadata with the last
snapshot. `push` had nothing to compare with, because the last snapshot is on
the server.

## Who should compare?

| | Traffic | Can it be wrong? |
|---|---|---|
| Client downloads the last file list | names, dates and every chunk hash | no |
| Client keeps a cache on disk | almost none | yes: after a GC, a damaged chunk, or another store |
| **Server compares** | names and dates | no |

The server has the old list and the store. It is the only one that also knows
if a chunk is still there.

## Decision

1. `POST .../snapshots/{id}/compare`: the client sends path, size, mode, times and
   inode of each file, sorted. The server answers with the *numbers* of the
   files to read. A file with a missing chunk counts as changed, so a push
   repairs damage like a local backup does.
2. The client reads and sends those.
3. `POST .../snapshots` with `"base": id`. Unchanged files are marked `"same"` and
   carry no chunks; the server takes them from the base. It checks the
   metadata and every chunk again, and refuses if they don't match.

Both lists are sorted by path, so the server walks them side by side: a merge
join. It needs one entry of each in memory, not a map of a million files.

Between 1 and 3 anything can change. A chunk that was collected gives 409, a base
that was forgotten gives 404. For both, the client starts again from 1.

## Measured (cloud VM, 2 cores, files in the page cache)

120,000 unchanged files, 1.7 GiB:

| | Before | After |
|---|---|---|
| Time | 15.6 s | 1.1 s |
| Requests | 120,002 | 4 |
| Files opened | 120,000 | 0 |

## Known limits
- The file list travels twice, once to compare and once to commit. Nothing on one
  machine; over a slow line, compressing it is the next step.
- Metadata can lie. A file changed without a new mtime *and* ctime is missed;
  `-full` reads everything.
