# doppel

A deduplicating storage platform built in Go, one layer at a time: a duplicate
finder, a content-defined chunking engine, an S3-compatible API, a Kubernetes
operator, and a RAG layer on top.

Architecture diagrams, updated every week: [docs/architecture.md](docs/architecture.md)

## dupfind (Week 1)

`cmd/dupfind` finds files with identical content under a directory. It is a
deliberately **single-threaded** baseline that Week 2's concurrent version has to beat.

## Run

```bash
go run ./cmd/dupfind ~/Pictures
go run ./cmd/dupfind -json -min-size 1024 ~/Downloads
go run ./cmd/dupfind -v ~/   # also print files skipped due to errors
```

## Test and benchmark

```bash
go test -race ./...
go test -run x -bench . -benchmem ./internal/dupes
```

## How it works

1. **Walk** (`internal/scan`): collect regular files; skip symlinks, devices and
   empty files. A permission error on one folder is recorded, not fatal.
2. **Group by size** (`internal/dupes.BySize`): files of different sizes can't be
   identical, so sizes held by one file are dropped without being read.
3. **Hash candidates** (`internal/hashing`): SHA-256 of the full contents.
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
- [ ] Run on a real photo folder; record file count, time, duplicates found
- [ ] Decide on hardlinks (see open questions)

## Week 2 (next)

- Reuse read buffers; re-measure allocations
- Worker pool for hashing; benchmark 1 / 4 / 16 / 64 workers and find where disk I/O caps throughput
- Partial hash (first 4 KiB) before full hash; measure bytes read saved
- `context` cancellation on Ctrl-C
- Profile with `go test -cpuprofile` and `pprof`

## Open questions

- **Hardlinks:** two paths to the same inode look like duplicates but deleting one
  frees nothing. Detect via `(device, inode)` from `syscall.Stat_t`?
- **Files changing mid-scan:** size at walk time may differ from size at hash time.
  Compare bytes read against the walked size and drop mismatches?
- **Hash choice:** SHA-256 is stdlib and hardware-accelerated on most CPUs; BLAKE3 is
  faster but an external dependency. Benchmark both in Week 2.
