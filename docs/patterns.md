# Patterns used in doppel

Every pattern here is in the code today. Each entry says where it lives, why it
was chosen, and what was rejected. Updated in the same commit that introduces or
changes a pattern.

| Week | Patterns added |
| --- | --- |
| 1 | Pipes and filters, cheapest-filter-first, strategy via function value, composition root, partial-failure tolerance, deterministic output, internal package boundary, table-driven tests, test double, ADRs, docs as code |
| 2 | Identity-before-content dedupe, platform implementation via build tags |

---

## Architectural patterns

### Pipes and filters
- **Where:** `scan.Walk` → `dupes.BySize` → hash → group by hash → sort ([architecture §3](architecture.md#3-week-1-data-flow-and-the-type-at-each-stage)).
- **Why:** each stage has one job and a typed input and output, so stages can be
  tested alone and replaced (Week 2 swaps the hash stage for a parallel one
  without touching the others).
- **Rejected:** one big function that walks and hashes as it goes. Simpler at
  first, but you can't filter by size before you've seen every file.

### Composition root
- **Where:** `cmd/dupfind/main.go` `run()`.
- **Why:** the only place that knows about flags, stdout, the real filesystem
  hasher and timing. Library packages receive what they need, so they stay
  testable and reusable (the S3 API in weeks 5-6 will call the same packages).
- **Rejected:** packages reading flags or global config directly.

### Internal package boundary (layering)
- **Where:** everything under `internal/`.
- **Why:** the Go compiler forbids imports from outside the module, so APIs can
  change freely until something is deliberately made public.

---

## Design patterns

### Strategy, as a function value
- **Where:** `dupes.HashFunc`, passed into `dupes.Find`.
- **Why:** the grouping algorithm doesn't care how a file is fingerprinted.
  Tests pass a fake; Week 2 passes a per-worker hasher; later weeks can pass
  BLAKE3 or a chunk-level hasher.
- **Go note:** a single-method strategy is idiomatic as a `func` type, not an
  interface. Use an interface once the strategy needs several methods.
- **Rejected:** `dupes` importing `hashing` directly (couples them, blocks fakes).

---

## Performance patterns

### Cheapest filter first
- **Where:** min-size check, symlink skip, hardlink skip, size grouping, then hashing.
- **Why:** each check costs less than the next and shrinks the input to it. Only
  the last step reads file contents. Real run: the walk took 0.24 s, hashing 78 s.
- **Lesson from data:** on a Downloads folder the size filter removed only 22%
  of files, because real duplicates always share a size. Filters must be
  judged on real data, not assumptions.

### Identity before content
- **Where:** `scan.Walk` + `identity()` in `inode_unix.go` (see [ADR 0003](decisions/0003-exclude-hardlinks.md)).
- **Why:** two paths to one inode are the same file. Checking (device, inode)
  is free metadata; hashing is the most expensive step. Only multi-link files
  are tracked, so the map stays empty on normal folders.

---

## Reliability patterns

### Partial-failure tolerance (collect errors, don't abort)
- **Where:** `scan.Result.Errors`, `dupes.Result.Errors`; only a bad root is fatal.
- **Why:** one unreadable file shouldn't kill a scan of 100 GB. Errors are kept
  and reported, never swallowed.

### Deterministic output
- **Where:** `sort.Slice` in `dupes.Find`, `sort.Strings` on paths.
- **Why:** Go map iteration is random. Deterministic output makes tests
  reliable and makes runs comparable.

---

## Portability patterns

### Platform implementation via build tags
- **Where:** `inode_unix.go` (`//go:build unix`) and `inode_other.go` (`//go:build !unix`).
- **Why:** `syscall.Stat_t` doesn't exist on Windows. Each file implements the
  same `identity()` function; the compiler picks one, so there are no runtime
  OS checks and both build. CI can verify with `GOOS=windows go vet ./...`.

---

## Testing patterns

### Table-driven tests
- **Where:** `TestFind`, `TestWalk`.
- **Why:** adding a case is one line; each case runs as a named subtest.

### Test double (stub)
- **Where:** `TestFindHashErrorIsNotFatal` passes a fake `HashFunc` that fails
  for one path.
- **Why:** reproduces "file deleted between walk and hash" without races or
  real filesystem tricks. Possible only because of the strategy pattern above.

---

## Process patterns

### Architecture decision records (ADRs)
- **Where:** `docs/decisions/`.
- **Why:** records the problem, options, choice and consequences when the
  decision is made. Interview answers come straight from these.

### Docs as code
- **Where:** `docs/architecture.md` (Mermaid), this file.
- **Why:** diagrams change in the same commit as the code, so they go through
  the same review and can't drift.
