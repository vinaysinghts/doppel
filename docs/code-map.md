# Code map: every file, every function, one run end to end

Read this beside the code. Line links point at the code as of the `blake3` branch;
the map is updated in the same commit as any change to files or functions.

**Suggested reading order:** `cmd/dupfind/main.go` → `internal/scan/scan.go` →
`internal/scan/state.go` → `internal/dupes/dupes.go` → `internal/hashing/hashing.go`.

---

## 1. Call graph

Numbers on the arrows are the order things happen in one run. Grey boxes are
goroutines started inside `Find`, not named functions.

```mermaid
flowchart TD
    subgraph MAIN["cmd/dupfind/main.go"]
        main["main()"]
        run["run()"]
        newhash["NewHash closure<br/>(defined in run)"]
        human["human()"]
    end

    subgraph SCAN["internal/scan/scan.go"]
        walk["Walk()"]
    end

    subgraph STATE["internal/scan/state.go + state_linux / darwin / other.go"]
        stateof["StateOf()"]
        sysstate["sysState()<br/>one per OS"]
        same["State.Same()"]
        known["State.Known()"]
    end

    subgraph INODE["internal/scan/inode_unix.go / inode_other.go"]
        identity["identity()"]
    end

    subgraph DUPES["internal/dupes/dupes.go"]
        find["Find()"]
        bysize["BySize()"]
        producer["producer goroutine"]
        workers["N worker goroutines"]
        closer["closer goroutine"]
        collector["collector loop<br/>(inside Find)"]
        wasted["Group.Wasted()"]
    end

    subgraph HASH["internal/hashing/hashing.go"]
        newhasher["New(algo)<br/>sha256 or blake3"]
        hfile["Hasher.File()"]
    end

    main -->|"1. Ctrl-C → ctx"| run
    run -->|"2"| walk
    walk -->|"3. per file"| identity
    walk -->|"4. per file"| stateof
    stateof --> sysstate
    run -->|"5"| find
    find -->|"6"| bysize
    find -->|"7"| producer
    find -->|"8. starts N"| workers
    find -->|"9"| closer
    workers -->|"10. once per worker"| newhash
    newhash -->|"11"| newhasher
    workers -->|"12. per candidate"| hfile
    hfile -->|"13. at open and after read"| stateof
    hfile --> known
    hfile --> same
    producer -. "jobs channel" .-> workers
    workers -. "results channel" .-> collector
    closer -. "close(results)" .-> collector
    collector -->|"14. per group"| wasted
    run -->|"15. print"| human

    classDef goroutine fill:#EFEFEF,stroke:#878787,color:#444444
    class producer,workers,closer goroutine
```

---

## 2. One run, step by step

`dupfind -workers 4 ~/Downloads`

| # | Where | What happens |
| --- | --- | --- |
| 1 | [`main()` main.go:27](../cmd/dupfind/main.go#L27) | `signal.NotifyContext` turns Ctrl-C into a cancelled `ctx`. Calls `run`. |
| 2 | [`run()` main.go:34](../cmd/dupfind/main.go#L34) | Parses flags: `-min-size`, `-workers`, `-hash`, `-json`, `-v`. Validates `-hash` once with `hashing.New` (exit 2 on a typo). |
| 3 | [`run()` main.go:59](../cmd/dupfind/main.go#L59) | Calls `scan.Walk(root, MinSize)`. |
| 4 | [`Walk()` scan.go:38](../internal/scan/scan.go#L38) | `filepath.WalkDir` visits every entry. Skips directories, symlinks, devices, files under min size. Records per-entry errors and keeps going. |
| 5 | [`identity()` scan.go:63](../internal/scan/scan.go#L63) → [inode_unix.go](../internal/scan/inode_unix.go) | For files with link count > 1: (device, inode) already seen → hardlink, skip. |
| 6 | [`StateOf()` scan.go:70](../internal/scan/scan.go#L70) → [state.go](../internal/scan/state.go) | Records size, mtime, ctime, inode into `File.State`. `sysState()` reads ctime from the OS-specific file. |
| 7 | [`run()` main.go:66](../cmd/dupfind/main.go#L66) | Calls `dupes.Find(ctx, files, Options{Workers, NewHash})`. `NewHash` (line 68) is a closure returning `hashing.New(algo)`'s `File` method. |
| 8 | [`Find()` dupes.go:104](../internal/dupes/dupes.go#L104) | `BySize` drops files whose size is unique (never read). Remaining candidates are flattened into one list. |
| 9 | [producer, dupes.go:125](../internal/dupes/dupes.go#L125) | Sends each candidate on the `jobs` channel; stops early if `ctx` is cancelled; closes `jobs`. |
| 10 | [workers, dupes.go:140](../internal/dupes/dupes.go#L140) | N goroutines. Each calls `NewHash()` once (its own buffer), then loops over `jobs`, calling `Hasher.File` and sending a `hashResult` on `results`. |
| 11 | [`Hasher.File()` hashing.go:81](../internal/hashing/hashing.go#L81) | Opens the file. fstat → `StateOf` → must `Same()` the walk-time state ([line 92](../internal/hashing/hashing.go#L92)). |
| 12 | hashing.go read loop | Reads 1 MiB at a time into the reused buffer, checks `ctx` before each read, feeds the hash (SHA-256 or BLAKE3, via `hash.Hash`). |
| 13 | [hashing.go:123](../internal/hashing/hashing.go#L123) | fstat again: state must be unchanged and bytes read must equal size. Otherwise `scan.ErrChanged`. |
| 14 | [closer, dupes.go:152](../internal/dupes/dupes.go#L152) | `wg.Wait()` until every worker exits, then `close(results)`. |
| 15 | [collector, dupes.go:160](../internal/dupes/dupes.go#L160) | The only writer of shared state. Sorts each result into: changed (skipped), error (recorded), or `byKey[(size, hash)]`. |
| 16 | [dupes.go:178](../internal/dupes/dupes.go#L178) | Keys with 2+ paths become `Group`s; paths sorted; `Wasted()` summed. |
| 17 | [dupes.go:189](../internal/dupes/dupes.go#L189) | Groups sorted by wasted bytes, largest first. Returns `Result` and `ctx.Err()`. |
| 18 | [`run()` main.go:74](../cmd/dupfind/main.go#L74) | Cancelled? Print partial counts, exit 130. |
| 19 | [`run()` main.go:93](../cmd/dupfind/main.go#L93) | Print JSON (with `algorithm`), or text with `human()` sizes and the summary line (with `hash`). With `-v`, list skipped files, ignored hardlinks, changed files. |

---

## 3. Files at a glance

| File | Package | Functions and types | Job |
| --- | --- | --- | --- |
| `cmd/dupfind/main.go` | `main` | `main`, `run`, `human` | Composition root: flags, signals, wiring, output |
| `internal/scan/scan.go` | `scan` | `File`, `Options`, `Result`, `Walk` | Find regular files, skip hardlinks, record state |
| `internal/scan/state.go` | `scan` | `State`, `StateOf`, `Known`, `Same`, `ErrChanged` | File metadata snapshot and comparison |
| `internal/scan/state_linux.go` | `scan` | `sysState` | ctime + inode on Linux (`Stat_t.Ctim`) |
| `internal/scan/state_darwin.go` | `scan` | `sysState` | ctime + inode on macOS (`Stat_t.Ctimespec`) |
| `internal/scan/state_other.go` | `scan` | `sysState` | No-op elsewhere (Windows) |
| `internal/scan/inode_unix.go` | `scan` | `fileID`, `identity` | (device, inode) and link count, Unix |
| `internal/scan/inode_other.go` | `scan` | `fileID`, `identity` | No-op elsewhere |
| `internal/dupes/dupes.go` | `dupes` | `HashFunc`, `Options`, `Group`, `Wasted`, `Stats`, `Result`, `BySize`, `Find`, `hashResult`, `groupKey` | Size filter, worker pool, grouping, sorting |
| `internal/hashing/hashing.go` | `hashing` | `Algorithm`, `SHA256`, `BLAKE3`, `Hasher`, `New`, `NewHasher`, `File` | Pluggable hash (SHA-256 or BLAKE3) with a reused buffer, change checks, cancellation |

Build tags decide which `*_linux.go`, `*_darwin.go`, `*_unix.go`, `*_other.go`
file is compiled; each pair defines the same function, so callers never check
the OS ([patterns](patterns.md)).

---

## 4. Data types: who creates them, who uses them

| Type | Defined in | Created by | Used by |
| --- | --- | --- | --- |
| `scan.File` | scan.go | `Walk` | `Find`, workers, `Hasher.File` |
| `scan.State` | state.go | `StateOf` (in `Walk` and `Hasher.File`) | `Hasher.File` via `Same` |
| `scan.Result` | scan.go | `Walk` | `run` (Files, Errors, Hardlinks) |
| `dupes.Options` | dupes.go | `run` | `Find` |
| `dupes.HashFunc` | dupes.go | `NewHash` closure → `Hasher.File` | workers |
| `hashResult` | dupes.go | workers | collector |
| `groupKey` | dupes.go | collector | collector (`byKey` map) |
| `dupes.Group` | dupes.go | `Find` | `run` output |
| `dupes.Stats` | dupes.go | collector | `run` summary and JSON |
| `dupes.Result` | dupes.go | `Find` | `run` |
| `hashing.Algorithm` | hashing.go | `-hash` flag in `run` | `hashing.New`, JSON output |
| `hashing.Hasher` | hashing.go | `New(algo)` (once per worker) | its worker only |

---

## 5. Tests: what each one proves

| Test | File | Proves |
| --- | --- | --- |
| `TestWalk` | scan_test.go | min-size filter, empty files and symlinks skipped |
| `TestWalkSkipsHardlinks` | scan_test.go | extra links skipped, real copies kept |
| `TestWalkMissingRoot` | scan_test.go | bad root is the only fatal error |
| `TestWalkUnreadableDirIsNotFatal` | scan_test.go | one unreadable folder doesn't stop the walk |
| `TestHasherFile` | hashing_test.go | correct SHA-256 (known test vectors); buffer reuse is safe |
| `TestBlake3Vectors` | hashing_test.go | correct BLAKE3 (official test vectors) |
| `TestNewRejectsUnknownAlgorithm` | hashing_test.go | a bad algorithm name is an error, not a silent default |
| `TestAlgorithmsDisagree` | hashing_test.go | the two names aren't wired to the same hash |
| `TestHasherDetectsChange` | hashing_test.go | 4 ways a file can change are all caught |
| `TestHasherUnchangedFilePasses` | hashing_test.go | no false "changed" on a stable file |
| `TestHasherStopsWhenCancelled` | hashing_test.go | cancelled ctx reads 0 bytes |
| `TestFind` | dupes_test.go | grouping, sorting, size filter; same output at 1 and 4 workers |
| `TestFindHashErrorIsNotFatal` | dupes_test.go | one failing file doesn't stop the run |
| `TestFindSkipsChangedFiles` | dupes_test.go | changed files stay out of groups, aren't errors |
| `TestFindRealFileChangedAfterWalk` | dupes_test.go | end to end: real walk + real hasher catch an edit |
| `TestFindOneHasherPerWorker` | dupes_test.go | factory called once per worker, not per file |
| `TestFindCancelStopsAndLeaksNothing` | dupes_test.go | cancel returns within 2 s, no goroutine left behind |
| `TestWastedBytes` | dupes_test.go | waste = size × (copies − 1) |
| `BenchmarkFind` | dupes_test.go | throughput at 1 / 2 / 4 / 8 workers |
| `BenchmarkHasherReuse` | hashing_test.go | allocations per hash with a reused buffer |
| `BenchmarkAlgorithms` | hashing_test.go | SHA-256 vs BLAKE3 throughput, same file, same Hasher |
