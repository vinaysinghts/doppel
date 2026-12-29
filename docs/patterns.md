# Patterns used in doppel

Every pattern here is in the code today. Each entry says where it lives, why it
was chosen, and what was rejected. Updated in the same commit that introduces or
changes a pattern.

| Week | Patterns added |
| --- | --- |
| 1 | Pipes and filters, cheapest-filter-first, strategy via function value, composition root, partial-failure tolerance, deterministic output, internal package boundary, table-driven tests, test double, ADRs, docs as code |
| 3 | Append-only log, segmented log, checksummed framing, group commit (leader/follower), write-then-ack, data before pointer, fail-stop on fsync error, skip-and-continue recovery, durable watermark, crash-injection test, exhaustive truncation test |
| 3 | Rebuildable cache (log as source of truth), checkpoint + replay, atomic file replace, fuzzy checkpoint, batching (one fsync per file), first-writer-wins with orphans, end-to-end verification |
| 3 | Structured logging, correlation ID (run_id), injected logger, stdout/stderr split, time accounting per stage (with idle), cheap-when-off logging |
| 3 | Profiling behind flags (CPU, heap, block, mutex, trace, live pprof), profile paths logged with run_id, runtime health in progress logs |
| 3 | Content-addressed metadata (manifest stored as chunks), commit-point file, incremental scan by metadata, untrusted-input restore (IsLocal, verify, temp + rename) |
| 3 | Mark and sweep, abort on incomplete mark, compaction with threshold, copy-then-delete ordering, compare-and-swap repoint, advisory file lock, crash injection per step |
| 3 | In-flight table (request coalescing), no hold-and-wait, short critical section |
| 3 | Job queue with per-resource serialization, server-sent events, drop slow consumers, localhost hardening (CSRF, DNS rebinding, CSP), one implementation behind two interfaces |
| AI-1 | Eval-driven development, baseline first, inverted index, test-data integrity test |
| 2 | Identity-before-content dedupe, platform implementation via build tags, worker pool (fan-out/fan-in), single writer, per-worker resource reuse, factory function, cooperative cancellation, graceful shutdown on signal, close-by-sender, leak test, optimistic concurrency (validate after read), sentinel error, test seam, strategy via standard interface (hash.Hash), validate at the edge, generic worker pool, rolling hash, normalized chunking, zero-copy callback, golden test (format freeze), fingerprint of fingerprints, raw-byte map keys, shared verification helper |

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
- **Where:** `dupes.HashFunc`, created per worker via `dupes.Options.NewHash`.
- **Why:** the grouping algorithm doesn't care how a file is fingerprinted.
  Tests pass a fake; Week 2 passes a per-worker hasher; later weeks can pass
  BLAKE3 or a chunk-level hasher.
- **Go note:** a single-method strategy is idiomatic as a `func` type, not an
  interface. Use an interface once the strategy needs several methods.
- **Rejected:** `dupes` importing `hashing` directly (couples them, blocks fakes).

### Strategy, via a standard interface
- **Where:** `hashing.New(algo)` stores any `hash.Hash` in the `Hasher`.
- **Why:** SHA-256 and BLAKE3 both implement Go's standard `hash.Hash`, so the
  hasher's buffer reuse, change checks and cancellation are written once and
  shared. Adding an algorithm is one `case`, not a new hasher type.
- **Rejected:** a separate `Blake3Hasher` type duplicating `File`.

### Validate at the edge
- **Where:** `run()` calls `hashing.New(algo)` once after parsing flags.
- **Why:** a typo in `-hash` fails immediately with exit 2, before the walk,
  instead of inside every worker. Inner code can then ignore that error safely.

### Factory function
- **Where:** `Options.NewHash func() HashFunc`, called once per worker.
- **Why:** a `Hasher` owns a buffer and is not safe to share. Passing a factory
  instead of a single hasher lets `Find` decide how many to make, and lets the
  caller decide what kind. `TestFindOneHasherPerWorker` proves it's one per
  worker, not one per file.

---

## Concurrency patterns

### In-flight table (request coalescing)
- **Where:** `store.claim` ([ADR 0015](decisions/0015-in-flight-table.md)).
- **Why:** many workers wanting the same new chunk produce one write. Same idea
  as Go's `singleflight`, but the others reuse the result without waiting.

### Break the cycle by not waiting
- **Where:** `Batch.Commit`: each batch fsyncs everything it depends on itself.
- **Why:** deadlock needs hold-and-wait. Nobody waits for another batch, so
  crossed dependencies (A needs B's chunk, B needs A's) are harmless.

### Short critical section
- **Where:** `inflightMu` covers lookup + append, never the fsync.
- **Why:** a lock held across a 3 ms flush would undo group commit.

### Batching durability (one fsync per file)
- **Where:** `store.Batch`: Add appends, Commit fsyncs once, then indexes.
- **Why:** 3 ms per fsync on the Mac. Per chunk, a 107 MiB tree would need
  ~14,000 fsyncs; per file it needed 9,652, and 0 on a re-run.

### Group commit (leader/follower)
- **Where:** `segment.Log.syncTo`: callers queue on `syncMu`; the leader
  fsyncs everything written so far; followers find `durable >= pos` and
  return without an fsync.
- **Why:** one fsync costs the same for 1 record or 100. Measured: 64
  writers, 119 fsyncs for 2000 Puts, 7.8× throughput, but median latency
  went up 8×. No timer, so a lone writer never waits for a batch.

### Worker pool (fan-out / fan-in)
- **Where:** `dupes.Find`: a producer sends candidates on `jobs`, N workers
  hash, results come back on `results` ([architecture §4](architecture.md)).
- **Why:** bounded parallelism. N workers means at most N open files and N
  buffers, whatever the file count. Measured on a real 122 GiB folder:
  near-linear to 4 workers, flat from 8 to 18 at ~13 GB/s
  ([ADR 0004](decisions/0004-worker-pool-and-buffer-reuse.md)).
- **Lesson:** more workers only help while the CPU is the bottleneck. Find the
  knee by measuring, then stop adding.
- **Rejected:** a goroutine per file (unbounded open files and memory).

### Generic worker pool
- **Where:** `pool.Run[J, R]`, used by `dupes.Find` and `chunkstat.Measure`.
- **Why:** the producer / workers / closer / collector code is the trickiest in
  the repo (see the Experiment 2 deadlock). Written once with generics, tested
  once for leaks and cancellation, reused everywhere. `newWorker` gives each
  goroutine private state; `collect` runs on the caller, so no mutex.
- **Rejected:** copying the 40 lines into each package (bugs fixed in one copy
  but not the other).

### Single writer (share memory by communicating)
- **Where:** the collector loop in `dupes.Find` is the only code that touches
  `byKey` and `Stats`.
- **Why:** no mutex, no lock contention, no data race by construction. Workers
  send values over a channel instead of writing shared state. This is Go's
  "don't communicate by sharing memory; share memory by communicating".
- **Rejected:** workers writing a shared map under a `sync.Mutex` (works, but
  every write contends and every reader must remember the lock).

### Close by the sender, close once
- **Where:** the producer closes `jobs`; a separate goroutine closes `results`
  after `wg.Wait()`.
- **Why:** closing tells receivers "no more values", so only the side that
  sends may close, and only when no one else can still send. `results` has N
  senders, so it can only be closed after all N have exited, which is exactly
  what `wg.Wait()` guarantees. Closing too early panics; never closing deadlocks.

### Cooperative cancellation
- **Where:** `context.Context` through `Find` into `Hasher.File`, checked
  between 1 MiB reads; the producer selects on `ctx.Done()`.
- **Why:** goroutines can't be killed from outside in Go; they must notice and
  return. Checking per buffer bounds the delay to one read, even on a 50 GB file.

### Graceful shutdown on signal
- **Where:** `signal.NotifyContext(ctx, os.Interrupt)` in `main`.
- **Why:** Ctrl-C cancels the context instead of killing the process, so files
  close and a partial summary prints. Exit status 130 is the Unix convention
  for "stopped by SIGINT".

---

## Performance patterns

### Rolling hash (Gear)
- **Where:** `chunk/fastcdc.go`: `h = h<<1 + gear[b]` per byte.
- **Why:** finding cut points needs a hash of "the last N bytes" at every
  position. Recomputing it is O(N) per byte; a rolling hash updates in O(1).
  Gear is the cheapest rolling hash: one shift, one table lookup, one add.

### Normalized chunking
- **Where:** `cdc.cut`: strict mask (`log2(avg)+2` bits) before `avg`, loose mask
  (`log2(avg)-2`) after.
- **Why:** with one mask, chunk sizes follow an exponential distribution (many
  tiny, some huge). Two masks pull sizes toward the average, so the index has
  fewer tiny entries. Measured: 9.4 KiB average for an 8 KiB target.

### Zero-copy callback
- **Where:** `Splitter.Split` passes `Chunk.Data` as a slice of its own buffer.
- **Why:** copying every chunk would touch every byte twice. The contract (valid
  only during the callback) is documented and the tests hash inside it.
- **Risk:** keeping the slice is a silent bug: the next chunk overwrites it.

### Fingerprint of fingerprints
- **Where:** `chunkstat.chunkFile` hashes the ordered chunk digests to get the
  whole-file digest.
- **Why:** each byte is hashed once, not twice. Correct because chunk boundaries
  depend only on content: equal files give equal chunk lists. The same idea as
  a Merkle root, and as a file manifest in the storage engine.

### Raw-byte map keys
- **Where:** `chunkstat.Digest` (`[32]byte`) as the key of the seen-chunks map.
- **Why:** a hex string is 64 bytes plus a string header; the array is 32 bytes,
  comparable, and needs no allocation. With millions of chunks, it halves the
  index memory.

### Per-worker resource reuse
- **Where:** `hashing.Hasher` keeps one buffer and one hash state; each worker
  keeps one `Hasher` for its lifetime.
- **Why:** allocating a 1 MiB buffer per file cost more than the hashing.
  Reuse alone was 9.2x faster with 635x less allocation.
- **Rejected:** `sync.Pool`. Workers live for the whole run, so a buffer per
  worker gives the same reuse with less code.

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

### Append-only, segmented log
- **Where:** `internal/segment`: records only ever appended; full segments
  sealed and a new file started ([ADR 0009](decisions/0009-segment-log-and-durability.md)).
- **Why:** sequential writes are fastest, a crash can only damage the tail of
  the last file, and old data is never half-overwritten. Segments make space
  reclamation possible later (GC rewrites one segment at a time).
- **Seen in:** Kafka, LSM-trees (RocksDB WAL and SSTables), Bitcask, ZFS ZIL.

### Checksummed record framing
- **Where:** `segment/record.go`: `magic | length | CRC32C | fingerprint | data`.
- **Why:** turns "the disk returned something" into "the disk returned what
  we wrote". The CRC covers the length too, so a bad length can't mislead the
  reader.

### Write-then-ack (durability before acknowledgement)
- **Where:** `Log.Put` returns only after an fsync covers the record.
- **Why:** an ack is a promise. Acking from the page cache would lose
  "successful" writes on power loss.

### Data before pointer
- **Where:** rule for the index (next step): write the index entry only after
  `Put` returns.
- **Why:** a crash in between leaves an orphan (wasted space, GC cleans it),
  never a pointer to data that isn't there.

### Fail-stop on fsync error
- **Where:** `Log.failed`, set when an fsync or write fails; every later call
  returns it.
- **Why:** after a failed fsync, a retry can falsely succeed (fsyncgate).
  Stop and recover from what's actually on disk.

### Log as source of truth, index as rebuildable cache
- **Where:** `internal/store`: every record carries its fingerprint, so
  `index` can always be rebuilt with `segment.Scan`
  ([ADR 0010](decisions/0010-index-checkpoint-and-store.md)).
- **Why:** a lost or damaged index costs time, never data. Same split as a
  database's WAL and its tables, or Kafka and its consumers' state.

### Checkpoint + replay
- **Where:** `index.WriteCheckpoint` saves entries plus the log position they
  cover; `store.Open` loads it and replays only `ScanFrom(covers)`.
- **Why:** restart time grows with the tail since the last checkpoint, not
  with the whole log.

### Atomic file replace (write temp, fsync, rename, fsync dir)
- **Where:** `index.WriteCheckpoint`.
- **Why:** readers see the old file or the complete new one, never half.
  Each step is needed: skip the first fsync and the rename can point at
  empty blocks; skip the directory fsync and the rename can vanish.

### Fuzzy checkpoint
- **Where:** `Store.Checkpoint`, `Store.batches`.
- **Why:** writers never stop. The checkpoint covers the log up to the start of
  the oldest open batch, and replaying the rest twice does no harm. It
  replaced a barrier that had to wait for every open batch (ADR 0022).

### End-to-end verification
- **Where:** `Store.Get` re-hashes the data and compares to the fingerprint;
  `doppel verify` does it for every record.
- **Why:** the CRC proves the record wasn't damaged; the hash proves the index
  pointed at the right record. Different failures, both checked.

### Content-addressed metadata
- **Where:** `snapshot.WriteManifest`: the sorted manifest stream is chunked
  and stored like file data ([ADR 0013](decisions/0013-manifests-snapshots-incremental.md)).
- **Why:** an unchanged folder produces the same manifest bytes, so its
  second snapshot costs 0 new chunks. Same idea as git trees.

### Commit-point file
- **Where:** `snapshot.Save`, written last.
- **Why:** a backup exists exactly when its snapshot file does. Everything
  before it is safe to crash in; nothing after it can be half-done.

### Incremental scan by metadata
- **Where:** `unchanged` in `cmd/doppel/ingest.go`.
- **Why:** comparing size, mtime, ctime and inode from the walk avoids
  opening unchanged files: ~6 ms each on the user's Mac. ctime because mtime
  can be set back by tools.

### Restore treats the manifest as untrusted input
- **Where:** `restore` / `restoreFile`: `filepath.IsLocal` on every path,
  every chunk through `store.Get`, temp name + size check + rename.
- **Why:** a damaged or hostile manifest must not write outside the target
  (path traversal), and a half-restored file must never look complete.

### Mark and sweep (and abort on an incomplete mark)
- **Where:** `snapshot.NewMarker` (mark), `store.GC` (sweep)
  ([ADR 0014](decisions/0014-garbage-collection.md)).
- **Why:** no per-chunk counters to keep consistent through crashes. If any
  snapshot can't be read, GC stops: when unsure, delete nothing.

### Copy, then delete (compaction order)
- **Where:** `store.GC` steps 1–5.
- **Why:** live data is durable in its new place and the index and checkpoint
  point there before the old file goes. A crash leaves duplicates, never holes.

### Compaction threshold
- **Where:** `-min-garbage` (20%).
- **Why:** rewriting a mostly-live segment costs more writes than it frees.
  Measured: freeing 21.7 MiB cost 86.2 MiB of copying (write amplification).

### Advisory file lock
- **Where:** `store/lock_unix.go` (`flock`).
- **Why:** one process per store; the kernel releases it if the process dies.

### Skip and continue recovery
- **Where:** `Log.recoverTail`: skip a bad range, keep every valid record.
- **Why:** records are chunks named by their hash, so none depends on another.
  A database log can't do this: its records only make sense in order, which is
  why RocksDB stops at the first bad one (ADR 0024).

### Durable watermark
- **Where:** `segment.Options.Durable`, from the checkpoint's position.
- **Why:** the same bad bytes can be an unfinished write or damage. Only
  something written down earlier can tell which.

### Self-healing through content addressing
- **Where:** `store.Open` drops damaged chunks from the index.
- **Why:** the next backup stores them again, and every older snapshot that
  names the same hash is whole again.

### Optimistic concurrency (record a version, validate after use)
- **Where:** `scan.State` recorded in `scan.Walk`; `hashing.Hasher.File`
  re-checks it via `fstat` on the open handle before and after reading
  ([ADR 0005](decisions/0005-skip-files-changed-during-scan.md)).
- **Why:** files can change between the walk and the hash, or mid-read. Locking
  isn't enforceable on Unix and snapshots need privileges, so: assume no
  change, verify, and discard the result on conflict. Same idea as an ETag
  with `If-Match`, which the S3 API will use in weeks 5-6.
- **Detail:** ctime is compared because mtime can be restored by tools; inode
  catches replace-by-rename; checks go through the file descriptor so a path
  swapped mid-read can't fool them.
- **Rejected:** filesystem snapshots (per-OS, privileged), file locks (advisory).

### Shared verification helper
- **Where:** `scan.OpenStable` / `Stable.Check`, used by `hashing.Hasher.File`
  and `chunkstat`.
- **Why:** every reader must apply the same "did this file change?" checks
  (ADR 0005). One helper means one place to get it right.

### Sentinel error
- **Where:** `scan.ErrChanged`, checked with `errors.Is` in the collector.
- **Why:** "changed during scan" isn't a failure; it needs different handling
  (skip and list) from a read error (record as error). A sentinel lets callers
  branch on meaning while `fmt.Errorf("...: %w", ...)` still adds context.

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

### Crash injection per step
- **Where:** `TestGCCrashAtEveryStep` with the `gcHook` test seam.
- **Why:** a multi-step delete is only safe if every prefix of it is safe;
  test each prefix, reopen, and check every live chunk.

### Crash-injection test (real process kill)
- **Where:** `TestCrashKeepsAcknowledgedRecords`: re-runs the test binary as
  a child that Puts and prints acks; SIGKILLs it; every ack must read back.
- **Why:** the only honest test of "acked means kept". Lesson: SIGKILL never
  tore a write; power loss does, hence the next pattern.

### Exhaustive truncation / bit-flip test
- **Where:** `TestTornTailEveryCut` (every byte position of the last record),
  `TestRecordRoundTripAndRejectsDamage` (every bit of a record).
- **Why:** the input space is small enough to cover completely, so cover it
  instead of sampling.

### Table-driven tests
- **Where:** `TestFind`, `TestWalk`.
- **Why:** adding a case is one line; each case runs as a named subtest.

### Test seam (unexported hook)
- **Where:** `Hasher.afterRead`, set only by tests in package `hashing`.
- **Why:** "file modified while being read" is a race in real life. The hook
  runs between the last read and the final check, so the test reproduces it
  deterministically. Unexported, so production callers can't touch it.

### Golden test (format freeze)
- **Where:** `chunk/golden_test.go`.
- **Why:** chunk boundaries are a storage format. The test pins the Gear table
  and the exact chunk sizes for a fixed input; any change, even a "harmless"
  refactor, fails loudly. Verified by changing one table value and watching it fail.

### Read-size independence test
- **Where:** `TestSplitIgnoresReadSizes` (with `testing/iotest` one-byte, half
  and data+EOF readers).
- **Why:** files return full reads, networks return short ones. Boundaries must
  not depend on that, or the same content uploaded two ways would not dedupe.

### Test-data integrity test
- **Where:** `TestShippedEvalsReferenceRealDocs`, `TestShippedCorpusLoads`.
- **Why:** a typo in an eval file's document ID would silently count as a
  search miss and corrupt the metric. Test the test data.

### Goroutine leak test
- **Where:** `TestFindCancelStopsAndLeaksNothing`.
- **Why:** blocks every worker inside a fake hash, cancels, then checks that
  `Find` returns within 2 s and `runtime.NumGoroutine()` drops back to where it
  started. A leaked goroutine is a memory leak that no profiler points at.

### Same test, several worker counts
- **Where:** `TestFind` runs every case with 1 and 4 workers.
- **Why:** output must not depend on scheduling. Plus `go test -race -count=3`
  in development to shake out timing-dependent bugs.

### Test double (stub)
- **Where:** `TestFindHashErrorIsNotFatal` passes a fake `HashFunc` that fails
  for one path.
- **Why:** reproduces "file deleted between walk and hash" without races or
  real filesystem tricks. Possible only because of the strategy pattern above.

---

## AI / retrieval patterns

### Eval-driven development
- **Where:** `internal/evalset`, `testdata/triage/evals.jsonl`, `triage eval`.
- **Why:** retrieval quality can't be judged by trying a few queries. A fixed
  set of questions with known answers turns "seems better" into recall@k and
  MRR numbers, and every change must beat the previous numbers
  ([ADR 0008](decisions/0008-triage-assistant-retrieval.md)).
- **Lesson already:** 100% on 14 documents meant the test was too easy, not
  that search was good. Evals need distractors.

### Baseline first
- **Where:** BM25 (`internal/search`) before any embeddings or LLM.
- **Why:** without a cheap, well-understood baseline, no improvement can be
  claimed. BM25 is what Elasticsearch and Lucene use by default.

### Inverted index
- **Where:** `search.BM25.postings`: term → list of (document, count).
- **Why:** a query only touches documents that contain its words, instead of
  scanning every document. The same structure behind every search engine.

---

## Observability patterns

### Structured logging with a correlation ID
- **Where:** `cmd/doppel` `newLogger`: `log/slog`, text or JSON, every record
  carries `run_id` ([ADR 0011](decisions/0011-structured-logging-and-stage-timing.md)).
- **Why:** key=value lines can be filtered and aggregated by tools; one ID
  pulls one run out of a shared log. The seed of distributed tracing.

### Injected logger
- **Where:** `store.Options.Logger` (nil = silent).
- **Why:** a library never decides where output goes; the program does, and
  tests stay quiet.

### Report on stdout, logs on stderr
- **Where:** all `doppel` commands.
- **Why:** `> report.txt` and `2> trace.log` separate cleanly.

### Time accounting per stage, including idle
- **Where:** `stages` in `cmd/doppel`, `Batch.HashTime` and friends.
- **Why:** "it's slow" becomes "65% fsync wait" or "26% idle". Idle =
  workers × wall − busy time: the part a profiler of busy code never shows.

### Profiling behind flags, logged
- **Where:** `cmd/doppel/prof.go`: `-cpuprofile`, `-memprofile`,
  `-blockprofile`, `-mutexprofile`, `-trace`, `-pprof-addr`
  ([ADR 0012](decisions/0012-profiling.md)).
- **Why:** the stage table says which stage; pprof says which function or
  lock. Logging each file's path with the run's `run_id` keeps evidence tied
  to the run. Off by default: sampling costs a little, and a live pprof
  endpoint exposes internals.

### Runtime health in progress logs
- **Where:** `runtimeAttrs`: goroutines, live heap, GC runs, GC pause, GC CPU.
- **Why:** a goroutine leak or a growing heap shows up in the log long before
  it becomes a crash.

### Cheap when off
- **Where:** `logger.Enabled` check before building per-file attributes.
- **Why:** a million debug lines that aren't printed should cost nothing.

---

## Server and UI patterns

### One implementation behind two interfaces
- **Where:** `jobs.Runner` runs the CLI's own functions ([ADR 0016](decisions/0016-web-ui-and-job-queue.md)).
- **Why:** the UI can't disagree with the terminal.

### Per-resource job queue
- **Where:** `jobs.Manager.dispatch`: one running job per store.
- **Why:** turns "store is locked" errors into waiting in line; other stores
  aren't held up.

### Server-sent events, dropping slow consumers
- **Where:** `events`, `Manager.publish`.
- **Why:** one-way updates over plain HTTP. A full buffer drops the subscriber
  instead of blocking the job; it reconnects and re-fetches.

### Reserve the space, then fill it
- **Where:** the dock, each backup's line, and Details in `web/app.js`.
- **Why:** content that appears must not move what someone is reading or about
  to click. Every live value has a fixed slot that is there when idle.

### Localhost is not a security boundary
- **Where:** `guard` in `cmd/doppel/serve.go`.
- **Why:** any website can make the browser call 127.0.0.1. Host check, custom
  header, no CORS, strict CSP.

---

## Monitoring patterns

### Observer
- **Where:** `jobs.Observer`, `store.Options.ObserveFsync`.
- **Why:** the job queue and the store announce what happened without knowing
  that Prometheus exists. Dependencies point from the program to the library.

### Collect on demand
- **Where:** `Registry.Collect`, `collectStores`.
- **Why:** values that already exist on disk are read when asked. A copy
  updated on every change would drift and be lost at restart.

### Decorator (middleware)
- **Where:** `measure(guard(mux))` in `cmd/doppel/serve.go`.
- **Why:** counting and access checks wrap every route once, instead of being
  repeated in each. `statusWriter.Unwrap` keeps flushing working for streams.

### Alert on symptoms
- **Where:** `BackupTooOld` in `alerts.yml`.
- **Why:** "no recent backup" covers every cause, including ones nobody
  thought of. A list of causes covers only the listed ones.

### Bounded labels
- **Where:** `r.Pattern` as the route label; no run ID in any metric.
- **Why:** each new label value is a new series. IDs belong in logs.

---

## API patterns

### Content-addressed, idempotent writes
- **Where:** `PUT /v1/stores/{store}/chunks/{sha256}`.
- **Why:** the name is the hash of the content, so a retry can't do harm.
  Retries are what makes a network client reliable.

### Optimistic commit
- **Where:** `createSnapshot` answers 409 with the missing chunks.
- **Why:** conflicts with GC are rare. Checking at the end is simpler and safer
  than reserving at the start, which needs sessions, timeouts and cleanup.

### Backpressure, and retry with backoff and jitter
- **Where:** `Server.body` (503, `Retry-After`), `client.do` in `push.go`.
- **Why:** a full server that says so stays up; one that queues without limit
  runs out of memory. Random waits keep clients from coming back in step.

### Contract test
- **Where:** `TestSpecMatchesRoutes`, `setup` in `api_test.go`.
- **Why:** a hand-written description drifts from the code unless a test
  compares them.

### Merge join
- **Where:** `baseList.find` in `internal/api/api.go`.
- **Why:** both file lists are sorted by path. Walking them side by side
  compares a million files with one entry of each in memory.

### Move the question to the data
- **Where:** `POST .../compare`.
- **Why:** the old list is on the server. Sending names there is cheaper than
  sending the list here, and only the server knows if the chunks still exist.

### Check, then check again at the commit
- **Where:** `compare`, then `"same"` in `createSnapshot`.
- **Why:** the first answer may be out of date by the time it is used (TOCTOU).

## Sharing patterns

### Borrowing with reference counting
- **Where:** `shared.Stores.Borrow`, `Handle.Release`.
- **Why:** opening the store is slow and allowed once. The last user closes it.

### Fair read/write lock
- **Where:** `shared.queueLock`, `jobs.dispatch`.
- **Why:** first come, first served, so GC can't starve behind backups.

### Semaphore
- **Where:** `shared.Slot`, `Server.uploads`.
- **Why:** a buffered channel as a counter caps work in progress over all jobs.

---

## Garbage collection patterns

### Two-phase delete
- **Where:** `index.Prunable`, then `index.Claimed`.
- **Why:** the first phase can be undone by anyone who needs the chunk, so GC
  doesn't have to stop the others while it decides.

### Epoch wait (grace period)
- **Where:** `Store.Begin`, `Store.running`, step 2 of `Store.GC`.
- **Why:** only users that began before the flags were set can hold unseen
  references. Waiting for exactly those is enough, and always ends.

### Compare and swap
- **Where:** `Index.Use`, `Claim`, `Replace`, `Sweep`.
- **Why:** each changes an entry only if it still is what the caller saw.

### Packed flags (bitmask)
- **Where:** `index.with`, `flagsOf`, `bare`.
- **Why:** one read gives location and state together, at no extra memory.

---

## Safety patterns

### Fail closed
- **Where:** `zips.Zip.Covered`, GC refusing a partial mark, `-metrics-addr` off.
- **Why:** when an answer could lead someone to delete data, any doubt means
  "no". A wrong "no" costs disk space; a wrong "yes" costs photos.

---

### Report and continue
- **Where:** `segment.CheckSegment`, per-file errors in `dupes.Find` and ingest.
- **Why:** a checker that stops at the first problem hides how big the problem
  is. Collect every finding, then fail at the end.

---

## Triage patterns

### Tee (one record, two places)
- **Where:** `runlog.NewHandler`.
- **Why:** the terminal is for now, the file is for later. The code that logs
  knows about neither.

### Write-ahead note
- **Where:** `run` in `cmd/doppel/logs.go` writes "command started" first.
- **Why:** a killed process can't log its own death. A start with no end can.

### Known-answer test data
- **Where:** `doppel testdata`.
- **Why:** a ratio alone can't be wrong or right. The generator knows how many
  bytes are truly new, so the store can be compared with it.

### Marker file
- **Where:** `.doppel-testdata.json`.
- **Why:** a tool that overwrites files must know that they are its own.

## Cluster patterns

### Single writer
- **Where:** StatefulSet with one replica, plus the lock file of the store.
- **Why:** two writers would overwrite each other's records.

### Graceful shutdown
- **Where:** the end of `serve`.
- **Why:** pods are stopped every day. Unready first, then finish, then close.

### Liveness and readiness are different questions
- **Where:** `withProbes`.
- **Why:** "broken, restart me" and "busy, wait a moment" need different answers.

### Retry with a budget, on idempotent requests
- **Where:** `client.do`: 14 tries, backoff with jitter up to 5 s, about 40 s.
- **Why:** long enough for a pod to be replaced, short enough to report failure.

### Dead peer detection
- **Where:** `newTransport` and `quick`.
- **Why:** a lost machine is silent. Only a timeout tells silence from slowness.

### Fail closed
- **Where:** `serve` refuses to listen for others without a token.
- **Why:** forgetting a flag must not open the server.

## Client and agent patterns

### Long polling (inverted connection)
**Where:** `Hub.Poll`, `agentRun.loop`. The client asks, and the server answers when there
is work. **Why:** no open port on clients, and it passes routers and proxies.

### Reconciliation (level-triggered delivery)
**Where:** `Question.Running`, `Hub.Poll`. The agent states what it runs, and the server
compares that with what should run. **Why:** lost answers and restarts need no code of
their own. Kubernetes controllers work the same way.

### Identity from the credential
**Where:** `admitClients`, `clients.Name`. The name comes from the token, never from the
request. **Why:** a field that the caller fills in proves nothing.

### Allowlist, default deny
**Where:** `clientRoutes`. **Why:** a route that somebody adds later is closed until it is
opened on purpose.

### Enforce at the owner of the risk
**Where:** `allowedIn` in the agent. The server could check `-allow` too, but the files are
the client's, so the client decides, even if the server is taken over.

### Sequence numbers for exactly-once effect
**Where:** `Report.Seq`. Sending again is safe, because a number that was taken is ignored.

### Heartbeat with a fallback to polling
**Where:** `events` in `serve.go`, `connect` in `app.js`. The server sends a ping every 5 s.
If the page hears nothing for 12 s, it asks for the state every 2 s until the stream is
back. **Why:** a proxy may hold a stream back, or a connection may die without an error.
"No news" and "no connection" look the same unless you expect a regular sign of life.

## Health patterns

### Level-triggered check
- **Where:** `checkHealth` looks at the state now; the alerts look at changes
  (edge-triggered).
- **Why:** a check that asks "is it wrong now?" can't miss an event, and clears
  by itself. Kubernetes controllers work the same way.

### Single source of truth, enforced by a test
- **Where:** `TestHealthAndAlertsUseTheSameLimits`.
- **Why:** the limits live in Go and in YAML. A test is cheaper than generating one
  from the other, and just as strict.

### Downsampling
- **Where:** `trend.put` keeps the last point of each hour.
- **Why:** the size of the file depends on time, not on how many jobs run.

## Fault injection patterns

### Failpoint
- **Where:** `internal/faults`, called from the log, the index and snapshots.
- **Why:** the shipped code itself can be made to fail at an exact moment.

### Fail-safe default and server-side guard
- **Where:** `-practice`, and `practice.Store` checked for every request.
- **Why:** hiding a button protects nobody. A fault fires once unless asked
  otherwise, so a forgotten one can't break a store for good.

### Blast radius
- **Where:** `faults.Rule.Scope`.
- **Why:** real and practice stores share one server. A rule names the folders
  it may touch.

## Process patterns

### Architecture decision records (ADRs)
- **Where:** `docs/decisions/`.
- **Why:** records the problem, options, choice and consequences when the
  decision is made. Interview answers come straight from these.

### Docs as code
- **Where:** `docs/architecture.md` (Mermaid), this file.
- **Why:** diagrams change in the same commit as the code, so they go through
  the same review and can't drift.
