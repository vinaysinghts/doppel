# 0018: Reporting zips that hold nothing new

**Status:** accepted (`dupfind -zips`, `internal/zips`)

## Problem
A real folder of about 197 GiB had 51 GiB of exact duplicate files, but chunk
dedupe saved about 94 GiB. The likely source of the difference: cloud downloads
in 2 GB zips, kept beside the extracted photos. `dupfind` compares whole
files, so it could not say so, and "which zips can I delete?" had no answer.

## Options
1. **From chunks:** report how much of each file's chunks appear in other
   files of a snapshot. Fast (reads only the manifest) and works for any
   format. But the chunks at both edges of every photo differ, so a fully
   covered zip shows about 98%, and nobody should delete on 98%. A compressed
   zip shows 0% although its contents are all there.
2. **From files (chosen):** compare each file inside the zip with the files
   outside it. Exact, handles compressed zips, and can name what is missing.
   Understands only zip.

## Decision
- Sizes first: an entry is decompressed only if a file outside has its exact
  size. Same idea as ADR 0001, and the zip's directory gives sizes for free.
- Then a full SHA-256 of both. The zip stores a CRC-32 per file, but 32 bits
  is meant to catch damage, not to decide what can be deleted.
- **A zip never covers another zip.** Two copies of one archive would
  otherwise each make the other look safe to delete.
- **Any doubt is "not covered":** damaged, encrypted, cut short, changed while
  being read, or a symlink inside.
- Sizes in a zip are claims, so reading stops one byte past the claimed size
  (zip bombs).
- It reports and never deletes.

## Known limits
- Content only: names, folders and dates in the zip may differ from outside.
- Zips made on a Mac contain `__MACOSX` metadata files that exist nowhere
  else, so they show as not covered. `-v` lists what is missing.
- Only looks inside the folder it was given. No tar, 7z or nested zips.

## Interview angle
"Chunk dedupe told me 47% was redundant but not what I could delete. Those are
different questions: for saving space an approximate match is fine, because
the store keeps every byte. For deleting, one missing photo is a failure, so I
compared full files and made every doubt a no."
