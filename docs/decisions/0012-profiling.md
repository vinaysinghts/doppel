# 0012: Built-in profiling flags, logged; runtime health in progress logs

**Status:** accepted (`cmd/doppel/prof.go`)

## Problem
The stage table (ADR 0011) says *which stage* takes the time. It can't say
*which function* burns CPU, *which lock* is contended, or *what allocates*.
Go has profilers for each; they should be one flag away, and their output
should be recorded in the log next to the run that produced it.

## Decision
Flags on every `doppel` command:

| Flag | Question it answers | Open with |
| --- | --- | --- |
| `-cpuprofile F` | Which functions use CPU? | `go tool pprof -top F` or `-http :8080 F` |
| `-memprofile F` | What allocates, and what's still live? | `go tool pprof -sample_index=alloc_space -top F` |
| `-blockprofile F` | Where do goroutines wait (channels, locks, select)? | `go tool pprof -top F` |
| `-mutexprofile F` | Which locks are contended? | `go tool pprof -top F` |
| `-trace F` | What did each goroutine do over time? | `go tool trace F` |
| `-pprof-addr host:port` | All of the above, live, while it runs | browser or `go tool pprof http://…` |

- Each profile written is logged (`msg="profile written"`) with its path,
  size and the exact command to open it, so it stays tied to its `run_id`.
- Progress and finish logs carry runtime health: goroutines, live heap, heap
  from the OS, total allocated, GC runs, total GC pause, GC CPU share.
- Block and mutex profiling sample (waits ≥ ~10 µs; 1 in 10 contention events)
  and are only switched on when asked for: they cost a little while on.
- Live profiles listen only where told (`-pprof-addr`); never by default,
  since `/debug/pprof` exposes internals.

## Findings (Go toolchain dir, 286 MB, 14,162 files, 2-CPU VM)

**First ingest, CPU:** 60% in syscalls (writes, fsync, reads), SHA-256 9%
(hardware SHA-NI), FastCDC `cut` 6%, memmove 5%. Disk-bound, as the stage
table said.

**Re-run (writes nothing), CPU:** SHA-256 23%, FastCDC 22%, syscalls 18%,
**CRC32C 7%**. The CRC is the surprise: `store.Open` re-verifies every record
in the active segment (here ~240 MB) on every open, even after a clean
shutdown. A clean-shutdown marker would let Open skip that scan, at the cost
of trusting the marker. Noted, not changed yet.

**Mutex:** 92.5% of contention is in `segment.(*Log).Sync`: workers queued
behind the group-commit leader's fsync. That's the design working; it shows
up as "contention" because followers wait on a lock. Reading a profile
needs the design in your head.

**Block:** most blocked time is pool plumbing (`select`, channel receive,
`WaitGroup.Wait`): idle workers and the collector waiting. Matches the idle
row in the stage table.

**Allocations:** 42.6 MB total for 241 MiB ingested. Top: `Batch.Add` (a map
and slice per file), the directory walk, index growth. Live heap stayed
under 7 MiB.

## Interview angle
"Two levels of observability: a stage table says where time goes; pprof says
which function or lock. The mutex profile blamed my group commit, which was
correct and intended. The CPU profile of a no-write re-run found 7% spent
re-verifying the log on open, which led to a clean-shutdown-marker idea with
a trust trade-off."
