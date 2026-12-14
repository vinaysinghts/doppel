# 0003: Exclude hardlinks during the walk

**Status:** accepted (Week 2)

## Problem
Two paths can point at the same inode. Week 1 hashed both, found identical
content, and reported a duplicate with "recoverable" space. Deleting one path
frees nothing: the bytes stay on disk until the last link is gone. On a real
cleanup, that overstates savings and could mislead a user into deleting files
for no gain.

## Options
1. Detect after hashing: compare inodes inside each duplicate group.
2. Detect during the walk: keep the first path to each (device, inode), skip the rest.
3. Report hardlinks as their own category instead of skipping them.

## Decision
Option 2. Identity is free metadata from `stat`, so the check costs nothing
compared with hashing, and skipped paths are never opened or read.

Only files with link count > 1 are tracked, so the `seen` map stays empty on
folders without hardlinks. The key includes the device number because inode
numbers are only unique within one filesystem.

The skipped paths are still reported (`-v` and the summary line), so nothing
disappears silently.

## Consequences
- Platform-specific: uses `syscall.Stat_t` under a `unix` build tag. On Windows
  every path is treated as a separate file (detection not implemented).
- Which path is kept depends on walk order. `WalkDir` is lexical, so the result
  is deterministic.
- Not covered: APFS clones and reflinks (copy-on-write copies with different
  inodes that share blocks). Those need filesystem-specific APIs.

## Interview angle
"A duplicate finder's job is to estimate recoverable space. Hardlinks look like
duplicates by content but are one file by identity, so I deduplicate on
(device, inode) before hashing. Cheaper and more correct."
