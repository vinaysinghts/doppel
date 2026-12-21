# 0011: Structured logs with a run ID, progress, and per-stage timing

**Status:** accepted (`cmd/doppel`, `internal/store`)

## Problem
Ingesting ~/Documents (947,527 files) took 6 minutes and printed nothing until
the end. `top` showed the process "stuck" and the user couldn't tell slow from
hung. A re-run that wrote nothing still took 5 minutes at 107 MB/s, and
nothing said why.

## Decision

1. **Structured logs (`log/slog`)**: key=value text by default, JSON with
   `-log-format json` for tools (`jq`, Loki, Elasticsearch). Levels:
   - `info`: start, index ready, walk done, progress every 5 s, checkpoint,
     finish;
   - `warn`: slow files (`-slow`, default 1 s), files changed while read;
   - `debug`: every file and every batch commit, with its stage times; every
     orphan with its fingerprint.
2. **Logs to stderr, the report to stdout.** Redirecting one never mixes in
   the other. `-log-file` sends logs to a file.
3. **A `run_id` on every line**, the simplest trace ID: pull one run out of a
   shared log with `grep run_id=…`. Distributed tracing (OpenTelemetry spans
   across services) comes with the API.
4. **The store doesn't choose where logs go.** It takes a `*slog.Logger` in
   `Options` (nil = silent): dependency injection, so a library never prints
   on its own and tests stay quiet.
5. **Per-stage timing**: each file's time is split into open, read + chunk,
   hash, index lookup, append, fsync wait, change check. Summed over files
   and compared with workers × wall time, the leftover is **idle**: workers
   with nothing to do. The report prints the table sorted by share.
6. **Logging costs nothing when off**: per-file attributes are built only if
   `logger.Enabled` says the level will print.

## First results (Go source tree, 2-CPU cloud VM)

| Stage | First ingest | Re-run |
| --- | ---: | ---: |
| fsync wait | 65.2% | 0% |
| read + chunk | 22.5% | 37.5% |
| idle | 3.4% | 25.7% |
| hash | 1.9% | 19.7% |
| open file | 1.9% | 13.2% |

The first run waits on the disk; the re-run is CPU and syscalls. On the
user's Mac the same table will show whether the 5-minute re-run is read
speed, per-file open cost (e.g. an endpoint security agent scanning every
open, or files synced by iCloud), or something else. To be measured.

## The Mac re-run, explained (21 Dec 2026)
~/Documents, 947,527 files, 31.3 GiB, 18 workers, everything already stored:

| Stage | Worker time | Share | Per file |
| --- | ---: | ---: | ---: |
| open file (open + fstat) | 1h33m22s | **99.0%** | 5,913 µs |
| read + chunk | 31.5 s | 0.6% | 33 µs |
| idle | 12.6 s | 0.2% | 13 µs |
| hash | 12.5 s | 0.2% | 13 µs |
| index lookup | 1.3 s | 0.0% | 1 µs |

- doppel's own work is about 60 µs per file. **Opening each file costs ~5.9 ms**,
  100× more, and it happens outside doppel, in the kernel.
- Whole-run rate: about 3,000 opens per second however the work is split, the
  sign of a shared bottleneck. Leading suspect: an endpoint security agent
  that checks every open (macOS Endpoint Security "auth open" events). Tests
  to confirm: `cat` the same files without doppel, and compare files/s at
  1, 4 and 18 workers.
- Downloads (few, large files) never showed this: the cost is per open, so it
  only hurts folders of many small files.
- **Design consequence:** the only way to make a re-run fast here is to not
  open unchanged files: compare size, mtime, ctime and inode from the walk
  with what the last run recorded. That is what file manifests (next step)
  make possible, and how backup products do incremental scans.
- Secondary: live heap 639 MiB at the end. The index is ~128 MiB; most of the
  rest is the walk holding every path in memory. A streaming walk would cap it.

## Interview angle
"The tool printed nothing for 6 minutes, so I added structured logs with a run
ID, progress, slow-file warnings, and a breakdown of where each worker's time
went, including idle. The first table said 65% fsync wait; on a re-run, 0%.
Measure where time goes before optimizing anything."
