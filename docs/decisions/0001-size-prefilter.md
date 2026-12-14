# 0001: Group by size before hashing

**Status:** accepted (Week 1)

## Problem
Hashing reads every byte of every file. On a phone with 20,000 photos that is
tens of GB of I/O, most of it wasted on files that have no possible duplicate.

## Options
1. Hash every file.
2. Group by size first; hash only files that share a size with another file.
3. Group by size, then a cheap partial hash, then a full hash.

## Decision
Option 2 for Week 1. Size comes free from the directory walk, and two files of
different sizes cannot be identical.

## Consequences
- Files with a unique size are never opened. The test
  `all unique sizes are never hashed` asserts this.
- Photos and videos have widely varying sizes, so most files should be filtered
  out. **Measure the real ratio** (candidates ÷ files scanned) on a real photo folder.
- Option 3 is deferred to Week 2, where it can be justified with numbers.

## Interview angle
"The cheapest I/O is the I/O you skip. Size is free metadata, so it filters
before any byte is read."
