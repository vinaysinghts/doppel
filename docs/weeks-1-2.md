# Weeks 1 and 2: finding duplicates

How the project began: `dupfind`, its first measurements, and what they taught.
The backup engine came later; see [architecture.md](architecture.md).

## How dupfind works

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
- [x] Decide on hardlinks: excluded during the walk ([ADR 0003](decisions/0003-exclude-hardlinks.md))

## Week 2 results (same 2-core machine, page cache warm)

| Version | Time/op | Throughput | Allocated/op |
| --- | --- | --- | --- |
| Week 1 sequential | 627 ms | 105 MB/s | 1.08 GB |
| Week 2, 1 worker (buffer reuse only) | 68 ms | 962 MB/s | 1.7 MB |
| Week 2, 2 workers | 40 ms | 1,647 MB/s | 2.8 MB |
| Week 2, 4 workers | 33 ms | 1,991 MB/s | 4.9 MB |

Buffer reuse alone was 9x; workers added 2x on 2 cores. Details: [ADR 0004](decisions/0004-worker-pool-and-buffer-reuse.md).

**Real folder** (Downloads, 122.4 GiB, 18-CPU Mac, warm cache):

| Workers | 1 | 2 | 4 | 8 | 18 |
| --- | --- | --- | --- | --- | --- |
| Total | 52.7 s | 27.5 s | 14.8 s | 10.0 s | 10.0 s |
| GB/s | 2.49 | 4.78 | 8.92 | 13.18 | 13.17 |

Near-linear to 4 workers, flat from 8: the CPU stops being the limit at ~13 GB/s.

## Week 2 checklist

- [x] Exclude hardlinks ([ADR 0003](decisions/0003-exclude-hardlinks.md))
- [x] Reuse read buffers; re-measure allocations
- [x] Worker pool for hashing; benchmark 1 / 2 / 4 / 8 workers
- [x] `context` cancellation on Ctrl-C, goroutine-leak test
- [x] Rerun Downloads at 1 / 2 / 4 / 8 / 18 workers: knee at 8 (~13 GB/s, warm cache)
- [ ] Same sweep with a cold cache (`sudo purge` before each run) to find the SSD limit
- [x] Skip files that change during the scan ([ADR 0005](decisions/0005-skip-files-changed-during-scan.md))
- [x] BLAKE3 behind `-hash blake3`
- [x] BLAKE3 vs SHA-256 on the real folder: 2.1x faster at 1 worker, same ~13 GB/s ceiling at 8
- [ ] Find out why one BLAKE3 worker reaches 5.5 GB/s (arm64 SIMD or hidden goroutines?) ([ADR 0006](decisions/0006-hash-algorithm-fixed-not-auto.md))
- [ ] Partial hash (first 4 KiB): only if the jq count shows many non-duplicate candidates
- [ ] Profile with `go test -cpuprofile` and `pprof`
- [x] FastCDC chunking with golden test; one-byte insert: 99.8% chunks reused vs 0% fixed ([ADR 0007](decisions/0007-fastcdc-content-defined-chunking.md))
- [x] `chunkstat`: whole-file vs fixed vs FastCDC savings in one pass
- [x] `chunkstat` on Downloads (201 GiB): whole-file 25.6% saved; FastCDC 4/16/128 46.7% vs fixed 22 KiB 38.6% at equal chunk size; fixed wins at ~85 KiB (36.8% vs 34.9%, unexplained)
- [ ] Break chunkstat savings down by file extension to explain the 85 KiB result

## Open questions

- **Hash choice:** SHA-256 is hardware-accelerated on most CPUs; BLAKE3 may only
  be faster on x86. Fixed by configuration, never auto-detected ([ADR 0006](decisions/0006-hash-algorithm-fixed-not-auto.md)).
- **APFS clones and reflinks** share blocks, so deleting one may free little.
