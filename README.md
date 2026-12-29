# doppel

A deduplicating storage platform built in Go, one layer at a time: a duplicate
finder, a content-defined chunking engine, an S3-compatible API, a Kubernetes
operator, and a RAG layer on top.

Architecture diagrams, updated every week: [docs/architecture.md](docs/architecture.md)
Patterns in use and why: [docs/patterns.md](docs/patterns.md)
Every file and function, one run step by step: [docs/code-map.md](docs/code-map.md)

## Commands

- `cmd/dupfind` finds files with identical content under a directory. Week 1
  was a single-threaded baseline; Week 2 hashes on a worker pool.
- `cmd/chunkstat` measures how much space dedupe would save: whole files vs
  chunks (fixed-size or FastCDC). It only reads, never changes anything.
- `internal/segment` is the storage engine's data log: append-only
  segments, CRC32C-framed records, group commit, crash recovery
  ([ADR 0009](docs/decisions/0009-segment-log-and-durability.md)).
  `cmd/segbench` measures durable writes per second.
- `internal/store` dedupes on write: chunks go to the segment log, an
  in-memory index (checkpointed, rebuildable from the log) finds duplicates
  ([ADR 0010](docs/decisions/0010-index-checkpoint-and-store.md)).
  `cmd/doppel ingest` stores a folder; `stats` and `verify` inspect the store.
- Backups: each `doppel ingest` saves a snapshot (a sorted manifest of every
  file's metadata and chunks, itself stored as deduplicated chunks). Re-runs
  skip files whose size, mtime, ctime and inode are unchanged.
  `doppel restore` rebuilds files, verified chunk by chunk
  ([ADR 0013](docs/decisions/0013-manifests-snapshots-incremental.md)).
- Garbage collection: `doppel forget` removes snapshots, `doppel gc` marks
  every chunk still needed and compacts segments that are mostly garbage,
  crash-safely ([ADR 0014](docs/decisions/0014-garbage-collection.md)).
- Web UI: `doppel serve` runs backups, restores, checks and garbage collection
  as jobs on one page, with live progress and full output, on this machine only
  ([ADR 0016](docs/decisions/0016-web-ui-and-job-queue.md)).

  ![The doppel web UI during a backup](docs/ui.png)

  ![One file, chunk by chunk, and the files that share a chunk](docs/look-inside.png)

- Health in the UI: old or missing backups, damage, low disk space, and how
  stores grow ([ADR 0026](docs/decisions/0026-health-in-the-ui.md)).
- Kubernetes: a Helm chart with scheduled backups of volumes. CI installs it in a
  real cluster and kills the server in the middle of a backup
  ([ADR 0028](docs/decisions/0028-kubernetes.md)).
- Monitoring: `doppel serve` reports Prometheus metrics at `/metrics`.
  [`deploy/monitoring`](deploy/monitoring) starts Prometheus with tested alert
  rules and a Grafana dashboard
  ([ADR 0017](docs/decisions/0017-prometheus-metrics.md)).
- HTTP API: [`openapi.json`](internal/api/openapi.json) describes it, and
  `doppel push` uses it to back up a folder through a server, sending only
  chunks the store lacks
  ([ADR 0021](docs/decisions/0021-rest-api.md)). Several backups can run into
  one store at once ([ADR 0020](docs/decisions/0020-parallel-jobs.md)), also while
  garbage is collected ([ADR 0022](docs/decisions/0022-concurrent-gc.md)).
- `doppel testdata`: makes a folder whose dedupe answer is known, and with
  `-change` plays a day of work on it.
- `doppel logs`: what earlier runs did and why they failed. `triage logs`
  searches the incidents for the last failure.
- `doppel serve -practice`: a guided round of breaking and repairing a store,
  and faults on demand while jobs run: full disk, failed fsync, torn write,
  flipped bit, slow disk, killed process. Only on test data
  ([ADR 0025](docs/decisions/0025-practice-and-faults.md)).
- "Look inside" in the UI: a snapshot's folders, a file's chunks, who else uses
  a chunk, and the segments of a store
  ([ADR 0023](docs/decisions/0023-logs-test-data-viewer.md)).
- `cmd/triage` searches past incidents and runbooks, and measures search
  quality on an eval set: the retrieval half of the AI failure-triage
  assistant ([ADR 0008](docs/decisions/0008-triage-assistant-retrieval.md)).

## Run

Copy only the command lines: zsh, the default shell on a Mac, does not accept
pasted `#` comments. To allow them, run `setopt interactivecomments` once.

```bash
go run ./cmd/dupfind ~/Pictures
# which zips hold nothing that isn't also outside them? (never deletes)
go run ./cmd/dupfind -zips ~/Downloads
go run ./cmd/dupfind -json -min-size 1024 ~/Downloads
# also print skipped files and ignored hardlinks
go run ./cmd/dupfind -v ~/
# default: one worker per CPU
go run ./cmd/dupfind -workers 4 ~/Downloads
# default: sha256
go run ./cmd/dupfind -hash blake3 ~/Downloads
```

```bash
# FastCDC, 16/64/256 KiB
go run ./cmd/chunkstat ~/Downloads
# fixed 64 KiB chunks
go run ./cmd/chunkstat -mode fixed ~/Downloads
# smaller chunks
go run ./cmd/chunkstat -min 2 -avg 8 -max 64 ~/Downloads
go run ./cmd/chunkstat -hash blake3 -json ~/Downloads
```

The web UI does all of it, for all your stores at once. It remembers the stores
you use; add one made in the terminal with "Add an existing store".

```bash
# then open http://127.0.0.1:7420
go run ./cmd/doppel serve
# the same, with test data, damage and faults to practice on
go run ./cmd/doppel serve -practice
```

In a small Kubernetes cluster on your machine or in GitHub Codespaces (needs
docker, kind, kubectl and helm; Codespaces has them):

```bash
deploy/kubernetes/up.sh
```

Or in the terminal:

```bash
# writes real data
go run ./cmd/doppel ingest -store ~/doppel-store ~/Documents
# test data with a known answer, then a day of work on it
go run ./cmd/doppel testdata -to /tmp/work -size 500MiB
go run ./cmd/doppel testdata -to /tmp/work -change 5
# break one byte of a store that holds only test data, then verify and back up again
go run ./cmd/doppel damage -store /tmp/store

# what failed today, one run in full, and a zip for a bug report
go run ./cmd/doppel logs -errors
go run ./cmd/doppel logs -run last-failed
go run ./cmd/doppel logs -bundle report.zip
go run ./cmd/triage logs

# while serve runs: back up through its API, twice
go run ./cmd/doppel push -store ~/doppel-store ~/Pictures
# read every file again, even unchanged ones
go run ./cmd/doppel push -full -store ~/doppel-store ~/Pictures
# the API: list stores, then look around
curl -s http://127.0.0.1:7420/v1/stores
# while serve runs
curl -s http://127.0.0.1:7420/metrics | grep ^doppel
# for the next line, on a Mac
go run ./cmd/doppel serve -metrics-addr 127.0.0.1:7421
# Grafana on http://127.0.0.1:3000
docker compose -f deploy/monitoring/compose.yml up -d
go run ./cmd/doppel verify -store ~/doppel-store
go run ./cmd/doppel snapshots -store ~/doppel-store
# latest snapshot
go run ./cmd/doppel restore -store ~/doppel-store -to ~/restored
go run ./cmd/doppel forget -store ~/doppel-store -keep-last 3
go run ./cmd/doppel gc -store ~/doppel-store -dry-run
go run ./cmd/doppel ingest -store ~/doppel-store -cpuprofile cpu.pprof -mutexprofile mutex.pprof ~/Documents
go tool pprof -top cpu.pprof
go run ./cmd/doppel ingest -store ~/doppel-store -log-level debug -log-format json -log-file trace.jsonl ~/Documents
# 1/4/16/64 writers, every Put fsynced
go run ./cmd/segbench -dir ~/doppel-bench
go run ./cmd/triage search "backup failing no space left"
# recall@1/3/5 and MRR on testdata/triage
go run ./cmd/triage eval -v
```

dupfind and chunkstat: Ctrl-C stops promptly, prints how far it got, and exits with
status 130.

## Test and benchmark

```bash
go test -race ./...
go test -run x -bench . -benchmem ./internal/...
```

## How it works

1. **Walk** (`internal/scan`): collect regular files; skip symlinks, devices,
   empty files and extra paths to a hardlinked file. Each file's state (size,
   mtime, ctime, inode) is recorded. A permission error on one folder is
   recorded, not fatal.
2. **Group by size** (`internal/dupes.BySize`): files of different sizes can't be
   identical, so sizes held by one file are dropped without being read.
3. **Hash candidates** (`internal/hashing`): SHA-256 of the full contents, on N
   workers, each reusing one 1 MiB buffer. Files whose state changed before or
   during reading are skipped and listed as "changed during scan".
4. **Group by hash**: any hash with 2+ paths is a duplicate set, sorted by bytes wasted.

## Week 1 baseline (dev container, 2 vCPU Xeon)

| Benchmark | Time/op | Throughput | Memory/op | Allocs/op |
| --- | --- | --- | --- | --- |
| 1,000 × 64 KiB files, 99 duplicate groups | 420 ms | 156 MB/s | 1.08 GB | 14,045 |

**Finding:** 1.08 GB allocated per run for 64 MB of data. Each file gets a fresh
1 MiB read buffer. Fixing that (a `sync.Pool` or one buffer per worker) is the
first Week 2 task. Re-run on your own laptop and record your numbers here.

## Week 1 checklist

- [x] Walk a folder, skip non-regular files, survive per-file errors
- [x] Size pre-filter (unique sizes never read)
- [x] Full-content SHA-256, grouped results sorted by waste
- [x] Table-driven tests, race detector, baseline benchmark
- [x] Decision records in `docs/decisions/`
- [x] Run on a real folder: Downloads, 10,575 files, 122.4 GiB hashed in ~78 s
  (~1.6 GB/s, one core saturated), 1,943 duplicate groups
- [x] Decide on hardlinks: excluded during the walk ([ADR 0003](docs/decisions/0003-exclude-hardlinks.md))

## Week 2 results (same 2-core machine, page cache warm)

| Version | Time/op | Throughput | Allocated/op |
| --- | --- | --- | --- |
| Week 1 sequential | 627 ms | 105 MB/s | 1.08 GB |
| Week 2, 1 worker (buffer reuse only) | 68 ms | 962 MB/s | 1.7 MB |
| Week 2, 2 workers | 40 ms | 1,647 MB/s | 2.8 MB |
| Week 2, 4 workers | 33 ms | 1,991 MB/s | 4.9 MB |

Buffer reuse alone was 9x; workers added 2x on 2 cores. Details: [ADR 0004](docs/decisions/0004-worker-pool-and-buffer-reuse.md).

**Real folder** (Downloads, 122.4 GiB, 18-CPU Mac, warm cache):

| Workers | 1 | 2 | 4 | 8 | 18 |
| --- | --- | --- | --- | --- | --- |
| Total | 52.7 s | 27.5 s | 14.8 s | 10.0 s | 10.0 s |
| GB/s | 2.49 | 4.78 | 8.92 | 13.18 | 13.17 |

Near-linear to 4 workers, flat from 8: the CPU stops being the limit at ~13 GB/s.

## Week 2 checklist

- [x] Exclude hardlinks ([ADR 0003](docs/decisions/0003-exclude-hardlinks.md))
- [x] Reuse read buffers; re-measure allocations
- [x] Worker pool for hashing; benchmark 1 / 2 / 4 / 8 workers
- [x] `context` cancellation on Ctrl-C, goroutine-leak test
- [x] Rerun Downloads at 1 / 2 / 4 / 8 / 18 workers: knee at 8 (~13 GB/s, warm cache)
- [ ] Same sweep with a cold cache (`sudo purge` before each run) to find the SSD limit
- [x] Skip files that change during the scan ([ADR 0005](docs/decisions/0005-skip-files-changed-during-scan.md))
- [x] BLAKE3 behind `-hash blake3`
- [x] BLAKE3 vs SHA-256 on the real folder: 2.1x faster at 1 worker, same ~13 GB/s ceiling at 8
- [ ] Find out why one BLAKE3 worker reaches 5.5 GB/s (arm64 SIMD or hidden goroutines?) ([ADR 0006](docs/decisions/0006-hash-algorithm-fixed-not-auto.md))
- [ ] Partial hash (first 4 KiB): only if the jq count shows many non-duplicate candidates
- [ ] Profile with `go test -cpuprofile` and `pprof`
- [x] FastCDC chunking with golden test; one-byte insert: 99.8% chunks reused vs 0% fixed ([ADR 0007](docs/decisions/0007-fastcdc-content-defined-chunking.md))
- [x] `chunkstat`: whole-file vs fixed vs FastCDC savings in one pass
- [x] `chunkstat` on Downloads (201 GiB): whole-file 25.6% saved; FastCDC 4/16/128 46.7% vs fixed 22 KiB 38.6% at equal chunk size; fixed wins at ~85 KiB (36.8% vs 34.9%, unexplained)
- [ ] Break chunkstat savings down by file extension to explain the 85 KiB result

## Open questions

- **Hash choice:** SHA-256 is hardware-accelerated on most CPUs; BLAKE3 may only
  be faster on x86. Fixed by configuration, never auto-detected ([ADR 0006](docs/decisions/0006-hash-algorithm-fixed-not-auto.md)).
- **APFS clones and reflinks** share blocks, so deleting one may free little.
