# 0004: Worker pool for hashing, one reusable buffer per worker

**Status:** accepted (Week 2)

## Problem
Week 1 hashed one file at a time and allocated a new 1 MiB buffer per file.
- The first real run (Downloads, 122.4 GiB) hashed at ~1.6 GB/s, about what one
  core can do with SHA-256, while an NVMe SSD can read 3-7 GB/s: CPU-bound.
- The benchmark allocated 1.08 GB to hash 64 MB: pure garbage-collector work.

## Options
| Option | Pros | Cons |
| --- | --- | --- |
| One goroutine per file | Trivial to write | 100k files = 100k goroutines and 100k buffers at once; no bound on open files or memory |
| Fixed worker pool, channels in and out | Bounded memory, bounded open files, tunable | More moving parts: who closes what |
| Pool + `sync.Pool` for buffers | Reuse without tying buffers to workers | Extra indirection; a pool can still drop buffers under GC pressure |
| Pool + one buffer per worker | Simplest reuse; zero allocation per file | Buffer memory = workers × 1 MiB |

## Decision
Fixed worker pool (fan-out / fan-in) with one `hashing.Hasher` per worker,
created by an `Options.NewHash` factory. A single collector goroutine owns all
maps and counters, so no mutex is needed. `context` cancellation is checked
between 1 MiB reads, so Ctrl-C stops even a huge file within one buffer.

`sync.Pool` was rejected: workers already live for the whole run, so a buffer
per worker gives the same reuse with less code.

## Results (same 2-core machine, 1,000 × 64 KiB files, page cache warm)

| Version | Time/op | Throughput | Allocated/op | Allocs/op |
| --- | --- | --- | --- | --- |
| Week 1 (sequential, new buffer per file) | 627 ms | 105 MB/s | 1.08 GB | 14,045 |
| Week 2, 1 worker (buffer reuse only) | 68 ms | 962 MB/s | 1.7 MB | 7,056 |
| Week 2, 2 workers | 40 ms | 1,647 MB/s | 2.8 MB | 7,060 |
| Week 2, 4 workers | 33 ms | 1,991 MB/s | 4.9 MB | 7,070 |
| Week 2, 8 workers | 35 ms | 1,877 MB/s | 9.0 MB | 7,094 |

- **Buffer reuse alone: 9.2x faster, 635x less allocation.** Allocating and
  zeroing 1 GB of buffers, then collecting it, cost more than the hashing.
- **Workers: 2x more on 2 cores**, flat past 4, slightly worse at 8 (more
  buffers, more scheduling, no more cores).
- Data was in the page cache, so this measures CPU, not disk. **Rerun on the
  real Downloads folder** to find where the SSD becomes the limit.

## Real-folder results (14 Dec 2026)

Downloads folder: 10,597 files, 8,277 candidates, 122.4 GiB (131.4 GB) hashed.
18-CPU Mac laptop, warm page cache (folder read in earlier runs).

| Workers | Total | Throughput | Speedup vs 1 | Per worker |
| --- | --- | --- | --- | --- |
| 1 | 52.7 s | 2.49 GB/s | 1.0x | 2.49 GB/s |
| 2 | 27.5 s | 4.78 GB/s | 1.9x | 2.39 GB/s |
| 4 | 14.8 s | 8.92 GB/s | 3.6x | 2.23 GB/s |
| 8 | 10.0 s | 13.18 GB/s | 5.3x | 1.65 GB/s |
| 18 (default) | 10.0 s | 13.17 GB/s | 5.3x | 0.73 GB/s |

- **1-4 workers: near-linear.** Each worker hashes ~2.2-2.5 GB/s, matching one
  core of hardware-accelerated SHA-256. CPU-bound.
- **Knee at 8: no gain from 8 to 18.** 13.2 GB/s is above what laptop SSDs read,
  so data came from the page cache. Likely ceiling: the kernel copying cached
  pages into user buffers (memory bandwidth), and/or only some of the 18 cores
  being performance cores. Predictions made before the run (1 worker ~55 s,
  2 workers ~28 s) held within 5%.
- **Not yet measured:** cold cache (`sudo purge` before each run). Expect the
  knee to move left, to wherever the SSD saturates.
- **Week 1 vs Week 2 on this folder:** 78.6 s (first run, likely colder cache)
  vs 10.0 s. The fair warm-vs-warm comparison is 1 worker at 52.7 s, since that
  isolates buffer reuse from the cache effect.

## Consequences
- Default workers = number of CPUs. On this machine 8 performs the same as 18,
  so the default wastes 10 MiB of buffers but costs no speed. Kept for now;
  revisit if cold-cache runs show more workers hurting (seek-bound disks would).
- Results arrive in any order, so paths and groups are sorted after collection.
- `Find` now takes a `context.Context` and returns `ctx.Err()`, with partial
  results, when cancelled.

## Interview angle
"I profiled before parallelising. The biggest win wasn't concurrency, it was
removing a per-file allocation: 9x. Then a bounded pool gave 2x on 2 cores,
flattening at the core count. Unbounded goroutines would have meant unbounded
open files and memory."
