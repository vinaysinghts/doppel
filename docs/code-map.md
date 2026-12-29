# Code map: every file, every function, each run end to end

Read this beside the code. Line links match the `fastcdc` branch; the map is
updated in the same commit as any change to files or functions.

**Two commands, one set of packages:**
- `dupfind` finds identical files (whole-file dedupe).
- `chunkstat` measures how much whole-file vs chunk-level dedupe would save.

**Suggested reading order:** `internal/scan` (walk, State, OpenStable) →
`internal/pool` → `cmd/dupfind` + `internal/dupes` + `internal/hashing` →
`internal/chunk` → `cmd/chunkstat` + `internal/chunkstat`.

---

## 1. Call graph

Numbers on the arrows are the order things happen. Grey boxes are goroutines
started by `pool.Run`, not named functions.

```mermaid
flowchart TD
    subgraph CMDS["cmd/dupfind/main.go · cmd/chunkstat/main.go"]
        main["main()<br/>Ctrl-C → ctx"]
        run["run()<br/>flags, validate, print"]
    end

    subgraph SCAN["internal/scan"]
        walk["Walk()"]
        identity["identity()<br/>inode_unix / inode_other"]
        stateof["StateOf() / sysState()<br/>state_linux / darwin / other"]
        openstable["OpenStable()"]
        check["Stable.Check()"]
    end

    subgraph POOL["internal/pool/pool.go"]
        prun["Run()"]
        producer["producer"]
        workers["N workers"]
        closer["closer"]
    end

    subgraph DUPES["internal/dupes/dupes.go"]
        find["Find()"]
        bysize["BySize()"]
        dcollect["collect: group by (size, hash)"]
    end

    subgraph HASH["internal/hashing/hashing.go"]
        hnew["New(algo) / NewHash(algo)"]
        hfile["Hasher.File()"]
    end

    subgraph CSTAT["internal/chunkstat/chunkstat.go"]
        measure["Measure()"]
        chunkfile["chunkFile()"]
        ccollect["collect: unique files, unique chunks"]
    end

    subgraph CHUNK["internal/chunk"]
        split["Splitter.Split()"]
        cut["cdc.cut() / fixed cut"]
    end

    main -->|"1"| run
    run -->|"2"| walk
    walk -->|"3"| identity
    walk -->|"4"| stateof
    run -->|"5a dupfind"| find
    run -->|"5b chunkstat"| measure
    find -->|"6"| bysize
    find -->|"7"| prun
    measure -->|"7"| prun
    prun --> producer
    prun --> workers
    prun --> closer
    workers -->|"8a dupfind"| hfile
    workers -->|"8b chunkstat"| chunkfile
    hnew -. "once per worker" .-> workers
    hfile -->|"9"| openstable
    chunkfile -->|"9"| openstable
    chunkfile -->|"10"| split
    split -->|"11 per chunk"| cut
    hfile -->|"12"| check
    chunkfile -->|"12"| check
    workers -. "results" .-> dcollect
    workers -. "results" .-> ccollect

    classDef goroutine fill:#EFEFEF,stroke:#878787,color:#444444
    class producer,workers,closer goroutine
```

---

## 2. `dupfind ~/Downloads`, step by step

| # | Where | What happens |
| --- | --- | --- |
| 1 | [`main()` dupfind/main.go:28](../cmd/dupfind/main.go#L28) | `signal.NotifyContext`: Ctrl-C cancels `ctx`. |
| 2 | [`run()` :75](../cmd/dupfind/main.go#L75) | Flags `-min-size -workers -hash -json -v`; `-hash` validated once ([:53](../cmd/dupfind/main.go#L53)). |
| 3 | [`scan.Walk` :60](../cmd/dupfind/main.go#L60) → [scan.go:39](../internal/scan/scan.go#L39) | Regular files only; hardlinks skipped via [`identity()` :64](../internal/scan/scan.go#L64); each file's [`State` :71](../internal/scan/scan.go#L71) recorded. |
| 4 | [`dupes.Find` :67](../cmd/dupfind/main.go#L67) → [dupes.go:100](../internal/dupes/dupes.go#L100) | `BySize` drops unique sizes; candidates go to [`pool.Run` :139](../internal/dupes/dupes.go#L139). |
| 5 | [pool.go:35](../internal/pool/pool.go#L35) | Producer ([:47](../internal/pool/pool.go#L47)) feeds jobs; N workers ([:62](../internal/pool/pool.go#L62)); closer ([:72](../internal/pool/pool.go#L72)); results read on the caller ([:78](../internal/pool/pool.go#L78)). |
| 6 | [`Hasher.File` hashing.go:88](../internal/hashing/hashing.go#L88) | `OpenStable` (changed since walk?), read 1 MiB at a time into the reused buffer, `Check` ([:117](../internal/hashing/hashing.go#L117)) (changed while reading?). |
| 7 | dupes.go `collect` | Single writer: changed → skipped list; error → errors; else `byKey[(size, hash)]`. |
| 8 | [dupes.go:141](../internal/dupes/dupes.go#L141), [:152](../internal/dupes/dupes.go#L152) | Keys with 2+ paths become groups; paths and groups sorted. |
| 9 | [`run()` :75](../cmd/dupfind/main.go#L75), [:94](../cmd/dupfind/main.go#L94) | Cancelled → exit 130. Else print JSON or text. |

## 3. `chunkstat ~/Downloads`, step by step

| # | Where | What happens |
| --- | --- | --- |
| 1 | [`main()` chunkstat/main.go:30](../cmd/chunkstat/main.go#L30) | Same Ctrl-C handling. |
| 2 | [`run()` :94](../cmd/chunkstat/main.go#L94) | Flags `-mode -min -avg -max -hash -workers -min-size -json -v`; [`opts.Validate()` :62](../cmd/chunkstat/main.go#L62) rejects bad mode, sizes or hash before reading. |
| 3 | [`scan.Walk` :68](../cmd/chunkstat/main.go#L68) | Same walk as dupfind. |
| 4 | [`chunkstat.Measure` :73](../cmd/chunkstat/main.go#L73) → [chunkstat.go:122](../internal/chunkstat/chunkstat.go#L122) | Every file (no size filter: partial overlaps need every file) goes to [`pool.Run` :169](../internal/chunkstat/chunkstat.go#L169). Each worker gets its own Splitter and two hashes. |
| 5 | [`chunkFile` :181](../internal/chunkstat/chunkstat.go#L181) | [`OpenStable` :183](../internal/chunkstat/chunkstat.go#L183), then [`Split` :191](../internal/chunkstat/chunkstat.go#L191). |
| 6 | [`Splitter.Split` chunk.go:94](../internal/chunk/chunk.go#L94) | Fill the buffer to max (or EOF), [`cut` :115](../internal/chunk/chunk.go#L115), emit the chunk, keep the tail, repeat. |
| 7 | [`cdc.cut` fastcdc.go:55](../internal/chunk/fastcdc.go#L55) | Skip `min` bytes; Gear hash `h = h<<1 + gear[b]`; strict mask until `avg`, loose mask until `max`; else forced cut. |
| 8 | chunkstat.go emit callback | Hash the chunk (digest written straight into a `[32]byte`), append `{digest, size}` to the manifest, feed the digest to the file hash. |
| 9 | [`s.Check` :207](../internal/chunkstat/chunkstat.go#L207), [`fileH.Sum` :211](../internal/chunkstat/chunkstat.go#L211) | Changed while reading → skipped. Else the file's fingerprint = hash of its chunk digests. |
| 10 | chunkstat.go `collect` | Single writer: count each file and chunk once in `seenFiles` / `seenChunks`; add stored bytes. |
| 11 | [`run()` :94](../cmd/chunkstat/main.go#L94) | Print JSON or text: whole-file vs chunk savings, chunk counts, average chunk size. |

---

## 3b. `triage eval`, step by step

| # | Where | What happens |
| --- | --- | --- |
| 1 | [`run()` :30](../cmd/triage/main.go#L30) | Pick the subcommand: `search` or `eval`. |
| 2 | [`runEval()` :92](../cmd/triage/main.go#L92) | Parse `-corpus -evals -v`. |
| 3 | [`index()` :47](../cmd/triage/main.go#L47) → [`corpus.Load` :37](../internal/corpus/corpus.go#L37) | Read every `.md` file: title, `key: value` metadata, `---`, body. Duplicate IDs are an error. Sorted by ID. |
| 4 | [`search.NewBM25` :44](../internal/search/bm25.go#L44) | [`Tokenize` :118](../internal/search/bm25.go#L118) each document; build the inverted index (term → documents and counts) and document lengths. |
| 5 | [`evalset.Load` :27](../internal/evalset/evalset.go#L27) | Read the JSON Lines questions, each with its relevant document IDs. |
| 6 | [`evalset.Run` :75](../internal/evalset/evalset.go#L75) | For each question call the searcher (a closure over the index), find the rank of the first relevant ID, add up recall@k and 1/rank. |
| 7 | [`BM25.Search` :66](../internal/search/bm25.go#L66) | Score only documents containing a query word: IDF × saturated term frequency, normalised by length. Sort, ties by document order. |
| 8 | `runEval` | Print recall@1/3/5, MRR, and (with `-v`) every missed question. |

`triage search` is steps 1, 3, 4 and 7, then prints the top k.

---

## 3c. `Log.Put` and `Open`, step by step (`internal/segment`)

| # | Where | What happens |
| --- | --- | --- |
| 1 | [`Open` :108](../internal/segment/segment.go#L108) | List `seg-*.log`, open each; none → [`startSegment` :234](../internal/segment/segment.go#L234) creates segment 1 and fsyncs the directory. |
| 2 | [`recoverTail` :167](../internal/segment/segment.go#L167) | [`decode` :59](../internal/segment/record.go#L59) records in the last segment until one fails. Clean end → done. |
| 3 | `recoverTail` | Bad record: [`nextValid`](../internal/segment/check.go) follows its length, else searches. Found → skip the range, keep the rest, continue in a new segment. Nothing → unfinished write, cut; unless the checkpoint says it was durable. fsync (ADR 0024). |
| 4 | [`Put` :331](../internal/segment/segment.go#L331) → [`append` :270](../internal/segment/segment.go#L270) | Under `mu`: if the record won't fit, [`rotate` :307](../internal/segment/segment.go#L307) (fsync old, new file, fsync dir). [`encode` :47](../internal/segment/record.go#L47) into the reused buffer, one `WriteAt` at `size`. Returns the Location and logical end position. |
| 5 | [`syncTo` :345](../internal/segment/segment.go#L345) | Already durable → return. Else queue on `syncMu`; check again (a leader may have covered us); snapshot `active` and `written`; fsync outside `mu` so appends continue; raise `durable`. |
| 6 | `syncTo` | fsync error → `failed` set; every later call returns it (fsyncgate). |
| 7 | [`Read` :393](../internal/segment/segment.go#L393) | `ReadAt` header + data at the Location, verify CRC. |
| 8 | [`Scan` :418](../internal/segment/segment.go#L418) | Every segment, every record, in order, CRC checked: how the index will be rebuilt. |

`segbench` ([`bench` :101](../cmd/segbench/main.go#L101)) runs N Puts across W
goroutines and reads [`Stats` :620](../internal/segment/segment.go#L620) for the fsync count.

---

## 3d. `doppel ingest DIR`, step by step (`internal/store`, `internal/index`)

| # | Where | What happens |
| --- | --- | --- |
| 1 | [`ingest` :75](../cmd/doppel/ingest.go#L75) | Parse flags, validate FastCDC params (default 4/16/128 KiB). |
| 2 | [`openStore` :123](../cmd/doppel/main.go#L123) → [`store.Open` :105](../internal/store/store.go#L105) | Open the segment log (torn tail cut). [`ReadCheckpoint` :194](../internal/index/index.go#L194): valid → [`FromCheckpoint` :242](../internal/index/index.go#L242) then [`ScanFrom` :444](../internal/segment/segment.go#L444) replays newer records; missing, damaged or ahead of the log → full replay. |
| 3 | `ingest` | `scan.Walk`, then `pool.Run`: one FastCDC splitter per worker. |
| 4 | [`ingestFile` :435](../cmd/doppel/ingest.go#L435) → [`NewBatch` :199](../internal/store/store.go#L199) | Open the file with `OpenStable`; start a batch (registers where the log ends, for checkpoints). |
| 5 | [`Batch.Add` :206](../internal/store/store.go#L206) | SHA-256 the chunk. In the index or already in this batch → dup, write nothing. Else `claim`: reuse the record if another batch is writing it, or `log.Append` (page cache only) and register it (ADR 0015). |
| 6 | [`Batch.Commit` :275](../internal/store/store.go#L275) | One `log.Sync` for the whole file (data), then [`index.Add` :54](../internal/index/index.go#L54) per entry (pointers). Then remove them from the in-flight table. Unregister the batch. |
| 7 | `ingestFile` | `Check` the file didn't change while read. |
| 8 | [`Checkpoint` :344](../internal/store/store.go#L344) | Barrier exclusive: [`End` :435](../internal/segment/segment.go#L435) + [`Entries` :91](../internal/index/index.go#L91). Release, then [`WriteCheckpoint` :139](../internal/index/index.go#L139): `.tmp`, fsync, rename, fsync dir. |
| 9 | `ingest` | Print files, chunks new vs dup, bytes written, % saved, fsyncs, orphans. |
| 10 | [`printStages`](../cmd/doppel/ingest.go) | Where worker time went: open, read + chunk, hash, index, append, fsync wait, check, idle (ADR 0011). |

Logging: [`newLogger`](../cmd/doppel/main.go) builds a `slog` logger (text or JSON, `run_id` on every line);
the store gets it through `store.Options.Logger`. A ticker goroutine logs progress from atomic counters the collector updates.

`doppel verify` ([`verify` :235](../cmd/doppel/main.go#L235)) scans every record, re-hashes it and checks it is indexed.
[`Store.Get` :328](../internal/store/store.go#L328) does the same check for one chunk.

---

## 3e. Logs, test data and the viewer

| You do | Runs | Which uses |
|---|---|---|
| any `doppel` command | `run` (logs.go) → `dispatch` (main.go) | `runlog.Files`, `runlog.NewHandler` |
| `doppel logs` | `runLogs` (cmd/doppel/logs.go) | `runlog.Read`, `runlog.Bundle` |
| `triage logs` | `runLogs` (cmd/triage/main.go) | `runlog.Read`, `search.BM25` |
| `doppel testdata` | cmd/doppel/testdata.go | nothing else in doppel, on purpose |
| Look inside a snapshot | `browse`, `file`, `chunkInfo` (app.js) | internal/api/view.go: `tree`, `layout`, `users` |
| Look inside a store | `segments` (app.js) | internal/api/view.go: `segments` → `store.Each` |

## 3f. `doppel restore`, from a file name to an offset

| # | Where | What happens |
|---|---|---|
| 1 | [`pickSnapshot`](../cmd/doppel/restore.go#L51) | Read `snapshots/ID.json`. It lists the hashes of the chunks that hold the manifest (the file list). |
| 2 | [`OpenManifest`](../internal/snapshot/snapshot.go#L89) → [`chunkReader.Read`](../internal/snapshot/snapshot.go#L109) | Fetch those chunks with `store.Get`, like any other chunk. |
| 3 | [`Reader.Next`](../internal/manifest/manifest.go#L144) | One entry per file: path, size, mode, time, and its chunk hashes **in file order**. |
| 4 | [`restore`](../cmd/doppel/restore.go#L73) | Keep the entries that start with `-only`. A folder is just a prefix. `Use` every chunk so GC leaves it alone. |
| 5 | [`restoreFile`](../cmd/doppel/restore.go#L238) | One worker per file. For each hash, in order: get the chunk, append it to `NAME.doppel-tmp`. |
| 6 | [`Store.Get`](../internal/store/store.go#L418) → [`Index.Get`](../internal/index/index.go#L82) | Hash → `Location` (segment, offset, length) from the map in memory. **This is where the segment and offset come from.** |
| 7 | [`Log.Read`](../internal/segment/segment.go#L414) | One `ReadAt` of 44 + length bytes at that offset. No searching. |
| 8 | [`decode`](../internal/segment/record.go#L59), then `Store.Get` | Check the CRC, then that the SHA-256 of the data is the hash we asked for. |
| 9 | `restoreFile` | Size matches the manifest → mode, time, rename to the real name. |

The index gets its locations from [`Batch.Commit`](../internal/store/store.go#L364)
when a chunk is stored, and from the checkpoint and the log when the store is
opened ([`store.Open`](../internal/store/store.go#L129)).

## 3g. Practice mode

| You do | Runs | Which uses |
|---|---|---|
| Practice panel | `renderPractice`, `practiceSteps` (app.js) | the job history, to know which steps are done |
| Make, add, change test data | `testdata` (cmd/doppel/testdata.go) | `practice.Marker` |
| Damage a byte | `damage` (cmd/doppel/damage.go) | `shared.WhileClosed`, `practice.Store` |
| Arm a fault | `armFault` (internal/api/faults.go) | `faults.Arm`; it fires in `faults.Hit` |
| Logs | `serveLogs` (cmd/doppel/logs.go) | `runlog.Read`, `runlog.Bundle` |

## 3h. Health and trends

| You see | Comes from | Which uses |
|---|---|---|
| Health line and panel | `renderHealthLine`, `renderHealth` (app.js) | `checkHealth` (cmd/doppel/health.go), sent with `/api/state` |
| Trend charts | `lines` (app.js) | `trend.of` through `/api/trend`; `trend.watch` fills it |
| Don't remind me | `POST /api/reminder` | `jobs.Manager.Mute` |

## 3i. `doppel push`, the second time

| # | Where | What happens |
|---|---|---|
| 1 | `push` → `client.changed` (cmd/doppel/push.go) | Find the newest snapshot of this folder, send names and dates |
| 2 | `Server.compare` (internal/api/api.go) | `baseList.find` + `File.describes`, and `Use` on each chunk |
| 3 | `client.sendFile` | Only for the files named in the answer |
| 4 | `Server.createSnapshot` | `"same"` files take their chunks from the base |

## 3j. In a cluster

| What | Where |
|---|---|
| Image: compiler in stage one, only doppel in stage two | `Dockerfile` |
| Server, volume, probes | `deploy/helm/doppel/templates/statefulset.yaml` |
| One CronJob per volume | `deploy/helm/doppel/templates/backups.yaml` |
| Who may connect | `deploy/helm/doppel/templates/networkpolicy.yaml`, `requireToken` (cmd/doppel/token.go) |
| Stop in order | the end of `serve`, `withProbes` (cmd/doppel/serve.go) |
| A cluster to try it / the checks in CI | `deploy/kubernetes/up.sh` / `check.sh` |

## 3k. Choosing a folder

| You do | Runs | Which uses |
|---|---|---|
| Browse | `pickFolder` (app.js) | `browseFolders` (cmd/doppel/serve.go): one folder at a time, on the machine doppel runs on |
| Type a path | `folderInput` (app.js) | `listFolders`: suggestions while typing |

## 3l. Adding a client and backing it up

1. **Add a client**: `POST /api/clients` → `Hub.Add` makes the token and saves its hash in
   `clients.json`. `connectDialog` in `app.js` shows it once.
2. On the client: `agent` asks for the token, takes a lock, `loop` checks the server with
   `GET /v1/stores`, then asks `POST /v1/agent/next` again and again.
3. On the server every request passes `admitClients` (`token.go`): the token becomes a
   name (`Hub.ByToken`, `clients.As`), and only `clientRoutes` are open.
4. `nextTask` (`internal/api/agent.go`) → `Hub.Poll` waits for a task.
5. **Browse**: `browse` → `Hub.Do` → the agent's `browseAllowed` → one `Report` with the list.
6. **Back up**: `runRequest.spec` → `clientPath` checks that the client is connected →
   `jobs.Submit` → the job runs `remoteBackup` → `Hub.Do`.
7. The agent's `start` → `work` → `backup`: `allowedIn` checks the folder, then `push` runs.
   `reporter` sends its output every 400 ms, or every 2 s when it is quiet.
8. `Hub.Report` hands each report to the waiting `Do`, which prints it as the job's own
   output. The answer carries `stop` if someone pressed Stop.
9. `createSnapshot` writes `Client: clients.Name(ctx)` into the snapshot. From then on
   `readState` lists it under that machine.

## 3m. Live updates in the page

1. `connect` (app.js) opens `/api/events`; `events` (serve.go) sends jobs, changes and a ping
   every `pingEvery`.
2. Each message sets `heard`. A `state` message makes `load` fetch `/api/state`.
3. Every 2 s a timer looks at `heard`. After `QUIET` without a message, or while the page
   waits for a new client, it calls `load` itself, and after `RETRY` opens a new stream.

## 3n. Containers and how to start them

| Want | Run | File |
| --- | --- | --- |
| The codespace itself | opened by GitHub | `.devcontainer/devcontainer.json`, `Dockerfile` |
| Docker inside the codespace | at every start | `.devcontainer/start-docker.sh` |
| A container that plays a laptop | `deploy/clients/laptop.sh NAME` | tested by `deploy/clients/check.sh` |
| A Kubernetes cluster with doppel | `deploy/kubernetes/up.sh` | `Dockerfile`, `deploy/helm/doppel` |
| Prometheus and Grafana | `docker compose -f deploy/monitoring/compose.yml up -d` | `deploy/monitoring` |

Pictures: [architecture.md, section 23](architecture.md#23-how-it-runs-processes-and-containers).

## 4. Files at a glance

| File | Package | Functions and types | Job |
| --- | --- | --- | --- |
| `cmd/dupfind/main.go` | `main` | `main`, `run` | Find identical files; flags, signals, output |
| `cmd/dupfind/zips.go` | `main` | `checkZips` | `-zips` report: covered, not covered, could not check (ADR 0018) |
| `cmd/chunkstat/main.go` | `main` | `main`, `run` | Measure whole-file vs chunk dedupe |
| `cmd/doppel/main.go` | `main` | `main`, `run`, `logFlags`, `addLogFlags`, `newLogger`, `openStore`, `stages`, `stats`, `verify` |
| `cmd/doppel/ingest.go` | `main` | `job`, `fileResult`, `relPath`, `unchanged`, `ingest`, `phases`, `jobsByIdx`, `printStages`, `ingestFile` | Incremental ingest: skip unchanged files, store the rest, write manifest + snapshot (ADR 0013) |
| `cmd/doppel/gc.go` | `main` | `forget`, `gc` | Forget snapshots; run mark-and-sweep GC (ADR 0014) |
| `cmd/doppel/serve.go` | `main` | `serve`, `guard`, `newHandler`, `events`, `runRequest.spec`, `cleanPath`, `inside`, `readState`, `listFolders` | HTTP API and web UI (ADR 0016) |
| `cmd/doppel/metrics.go` | `main` | `newServerMetrics`, `JobProgress`, `JobFinished`, `collectStores`, `collectRuntime`, `handler`, `measure` | What doppel reports to Prometheus (ADR 0017) |
| `cmd/doppel/verify.go` | `main` | `verify` | Check every record in parallel, then every snapshot (ADR 0019) |
| `cmd/doppel/push.go` | `main` | `push`, `client.do`, `findStore`, `sendFile` | Back up a folder through the API (ADR 0021) |
| `cmd/doppel/agent.go` | `main` | `agent`, `agentRun.loop`, `work`, `backup`, `browseAllowed`, `allowedIn`, `reporter`, `remoteBackup`, `clientPath` | Lets a server browse and back up this machine; the server's side of such a backup (ADR 0029) |
| `cmd/doppel/token.go` | `main` | `readToken`, `requireToken`, `clientRoutes`, `admitClients` | Who may do what |
| `internal/practice/practice.go` | `practice` | `Folder`, `Store` | Is this a folder or store made for practice? Only those may be damaged |
| `internal/runlog/runlog.go` | `runlog` | `Open`, `NewHandler`, `Files`, `Read`, `Bundle` | A log file for each run, for triage later |
| `cmd/doppel/diskfree_unix.go`, `diskfree_other.go` | `main` | | Free disk space, per operating system |
| `internal/scan/inode_unix.go`, `inode_other.go`, `state_linux.go`, `state_darwin.go`, `state_other.go` | `scan` | | Inode and change time, per operating system |
| `internal/clients/clients.go` | `clients` | `Hub`, `Open`, `Add`, `Remove`, `ByToken`, `List`, `Poll`, `Report`, `Do`, `As`, `Name` | The known machines, their tokens, and tasks for their agents |
| `internal/api/agent.go` | `api` | `nextTask`, `report` | The two routes that only agents use |
| `cmd/doppel/web/` | | `index.html`, `style.css`, `app.js` | The page: sections, dialogs, job details, chunk animation |
| `cmd/doppel/restore.go` | `main` | `snapshots`, `pickSnapshot`, `restore`, `restoreFile` | List snapshots; restore files verified chunk by chunk | Store a folder as deduplicated chunks; inspect and verify the store |
| `cmd/doppel/prof.go` | `main` | `profFlags`, `addProfFlags`, `start`, `writeProfile`, `runtimeAttrs` | Profilers behind flags, live pprof server, runtime health numbers (ADR 0012) |
| `cmd/segbench/main.go` | `main` | `main`, `run`, `bench`, `result` | Durable Puts/s, fsyncs, latency at 1–64 writers |
| `cmd/triage/main.go` | `main` | `main`, `run`, `index`, `runSearch`, `runEval` | Search incidents; score search on the eval set (ADR 0008) |
| `internal/scan/scan.go` | `scan` | `File`, `Options`, `Result`, `Walk` | Find regular files, skip hardlinks, record state |
| `internal/scan/state.go` | `scan` | `State`, `StateOf`, `Known`, `Same`, `ErrChanged` | File metadata snapshot and comparison |
| `internal/scan/state_{linux,darwin,other}.go` | `scan` | `sysState` | ctime + inode per OS |
| `internal/scan/inode_{unix,other}.go` | `scan` | `fileID`, `identity` | (device, inode) and link count |
| `internal/scan/stable.go` | `scan` | `Stable`, `OpenStable`, `Size`, `Check` | Open a file and verify it didn't change (ADR 0005) |
| `internal/pool/pool.go` | `pool` | `Size`, `Run[J, R]` | Generic fan-out / fan-in worker pool (ADR 0004) |
| `internal/dupes/dupes.go` | `dupes` | `HashFunc`, `Options`, `Group`, `Wasted`, `Stats`, `Result`, `BySize`, `Find`, `hashResult`, `groupKey` | Size filter, parallel hashing, grouping |
| `internal/hashing/hashing.go` | `hashing` | `Algorithm`, `SHA256`, `BLAKE3`, `NewHash`, `Hasher`, `New`, `NewHasher`, `File` | Pluggable whole-file hash with a reused buffer |
| `internal/chunk/chunk.go` | `chunk` | `Params`, `DefaultParams`, `Validate`, `Chunk`, `Splitter`, `NewFastCDC`, `NewFixed`, `Split` | Streaming splitter, zero-copy chunks |
| `internal/chunk/fastcdc.go` | `chunk` | `gear`, `cdc`, `newCDC`, `topBits`, `cut` | FastCDC cut-point algorithm (ADR 0007) |
| `internal/chunkstat/chunkstat.go` | `chunkstat` | `Mode`, `Options`, `Validate`, `Digest`, `ref`, `fileResult`, `Report`, `FileSavings`, `ChunkSavings`, `AvgChunk`, `Measure`, `chunkFile` | Whole-file and chunk dedupe measurement |
| `internal/units/units.go` | `units` | `Bytes` | Human-readable sizes |
| `internal/segment/record.go` | `segment` | `Fingerprint`, `checksum`, `encode`, `decode` | Record framing with CRC32C (ADR 0009) |
| `internal/segment/segment.go` | `segment` | `Location`, `Options`, `Recovery`, `Stats`, `Log`, `Open`, `recoverTail`, `startSegment`, `syncDir`, `Append`, `append`, `rotate`, `Sync`, `Put`, `syncTo`, `storeMax`, `Read`, `Scan`, `Close` | Append-only segment log, group commit, recovery |
| `internal/index/index.go` | `index` | `Entry`, `Index`, `New`, `Get`, `Add`, `Len`, `Entries`, `Checkpoint`, `WriteCheckpoint`, `ReadCheckpoint`, `FromCheckpoint` | Fingerprint → Location map; atomic checkpoint file (ADR 0010); GC flags: `Use`, `MarkPrunable`, `Claim`, `Unmark`, `Sweep` |
| `internal/store/store.go` | `store` | `Options`, `OpenReport`, `Stats`, `Store`, `Fingerprint`, `Open`, `Batch`, `NewBatch`, `Add`, `Commit`, `Put`, `Get`, `Checkpoint`, `Close` | Dedupe on write: log + index, data before pointer |
| `internal/store/gc.go` | `store` | `GCOptions`, `GCReport`, `GC`, `hook` | Sweep and crash-safe compaction (ADR 0014) |
| `internal/store/lock_unix.go`, `lock_other.go` | `store` | `lockDir` | One process per store (`flock`) |
| `internal/jobs/jobs.go` | `jobs` | `Spec`, `Run`, `Manager`, `Submit`, `dispatch`, `run`, `line`, `Cancel`, `Close`, `Subscribe`, `Observe` | Queue per store, progress from logs, history |
| `internal/api/api.go`, `openapi.json` | `api` | `Routes`, `missing`, `putBulk`, `putChunk`, `createSnapshot`, `listFiles`, `getFile`, `fileReader` | The HTTP API and its description |
| `internal/shared/shared.go`, `lock.go` | `shared` | `Borrow`, `Release`, `Slot`, `queueLock` | One open store for all jobs and requests (ADR 0020) |
| `internal/metrics/metrics.go` | `metrics` | `Registry`, `Counter`, `Histogram`, `Set.Gauge`, `Collect`, `Write` | Counters, histograms and the Prometheus text format |
| `internal/zips/zips.go` | `zips` | `Check`, `Zip.Covered` | Is every file in a zip also outside it? |
| `internal/segment/check.go` | `segment` | `CheckSegment`, `recordSize`, `nextValid` | Read a segment once, in a small window, and continue after damage |
| `internal/manifest/manifest.go` | `manifest` | `Entry`, `Writer`, `NewWriter`, `Add`, `Close`, `Reader`, `NewReader`, `Next`, `ReadAll` | Sorted binary file list: path, metadata, chunk fingerprints |
| `internal/snapshot/snapshot.go` | `snapshot` | `Snapshot`, `NewID`, `WriteManifest`, `OpenManifest`, `chunkReader`, `Save`, `List`, `Load`, `Latest`, `NewMarker`, `LiveSet`, `Forget` | Manifest in and out of the store; snapshot JSON as commit point |
| `internal/corpus/corpus.go` | `corpus` | `Document`, `Text`, `Load`, `parseFile` | Load incident / runbook markdown files |
| `internal/search/bm25.go` | `search` | `Hit`, `BM25`, `posting`, `NewBM25`, `Search`, `Tokenize` | Keyword search, the retrieval baseline |
| `internal/evalset/evalset.go` | `evalset` | `Case`, `Load`, `Searcher`, `Result`, `Miss`, `Run` | recall@k and MRR for any search function |

Build tags pick one of each `*_linux.go` / `*_darwin.go` / `*_unix.go` /
`*_other.go` set; each defines the same function, so callers never check the OS.

---

## 5. Data types: who creates them, who uses them

| Type | Defined in | Created by | Used by |
| --- | --- | --- | --- |
| `scan.File` | scan.go | `Walk` | `Find`, `Measure`, workers |
| `scan.State` | state.go | `StateOf` | `OpenStable`, `Stable.Check` |
| `scan.Stable` | stable.go | `OpenStable` | `Hasher.File`, `chunkFile` |
| `dupes.Options` / `HashFunc` | dupes.go | dupfind `run` | `Find` |
| `hashResult` | dupes.go | dupes workers | dupes `collect` |
| `dupes.Group`, `Stats`, `Result` | dupes.go | `Find` | dupfind output |
| `hashing.Algorithm` | hashing.go | `-hash` flag | `New`, `NewHash`, output |
| `hashing.Hasher` | hashing.go | `New` (once per worker) | its worker only |
| `chunk.Params` | chunk.go | `-min -avg -max` flags | `NewFastCDC`, `Validate` |
| `chunk.Splitter` | chunk.go | `NewFastCDC` / `NewFixed` (once per worker) | its worker only |
| `chunk.Chunk` | chunk.go | `Split` | emit callback only (Data is borrowed) |
| `chunkstat.Options` | chunkstat.go | chunkstat `run` | `Measure` |
| `chunkstat.Digest`, `ref` | chunkstat.go | `chunkFile` | `collect` (map keys) |
| `fileResult` | chunkstat.go | `chunkFile` | chunkstat `collect` |
| `chunkstat.Report` | chunkstat.go | `Measure` | chunkstat output |
| `segment.Location` | segment.go | `append` | caller of `Put` (the index, next) → `Read` |
| `segment.Position` | segment.go | `End` | `index.Checkpoint.Covers` → `ScanFrom` |
| `index.Checkpoint` | index.go | `Store.Checkpoint` | `WriteCheckpoint` / `ReadCheckpoint` / `store.Open` |
| `store.Batch` | store.go | `NewBatch` (one per file) | its worker only |
| `store.OpenReport` | store.go | `store.Open` | `doppel` output |
| `segment.Recovery` | segment.go | `Open` | caller: log or alert on `ValidAfterCut` |
| `segment.Log` | segment.go | `Open` | shared by all writers (safe for concurrent use) |
| `corpus.Document` | corpus.go | `Load` | `index`, output (ID, title) |
| `search.BM25`, `Hit` | bm25.go | `NewBM25` / `Search` | triage `searcher` closure |
| `evalset.Case` | evalset.go | `evalset.Load` | `Run` |
| `evalset.Searcher` | evalset.go | triage `runEval` (closure) | `Run`; later embeddings and hybrid plug in here |
| `evalset.Result`, `Miss` | evalset.go | `Run` | triage output |

---

## 6. Tests: what each one proves

| Test | File | Proves |
| --- | --- | --- |
| `TestWalk` | scan_test.go | min-size filter; empty files and symlinks skipped |
| `TestWalkSkipsHardlinks` | scan_test.go | extra links skipped, real copies kept |
| `TestWalkMissingRoot` | scan_test.go | a bad root is the only fatal error |
| `TestWalkUnreadableDirIsNotFatal` | scan_test.go | one unreadable folder doesn't stop the walk |
| `TestRunProcessesEveryJobOnce` | pool_test.go | no lost or duplicated jobs at 1 / 3 / 16 workers; one newWorker per worker |
| `TestRunCancelReturnsAndLeaksNothing` | pool_test.go | cancel returns within 2 s, no goroutine left behind |
| `TestSize` | pool_test.go | `<= 0` means one worker per CPU |
| `TestHasherFile` | hashing_test.go | correct SHA-256 (test vectors); buffer reuse is safe |
| `TestBlake3Vectors` | hashing_test.go | correct BLAKE3 (official vectors) |
| `TestNewRejectsUnknownAlgorithm` | hashing_test.go | a bad algorithm name is an error |
| `TestAlgorithmsDisagree` | hashing_test.go | the two names aren't wired to one hash |
| `TestHasherDetectsChange` | hashing_test.go | 4 ways a file can change are all caught |
| `TestHasherUnchangedFilePasses` | hashing_test.go | no false "changed" on a stable file |
| `TestHasherStopsWhenCancelled` | hashing_test.go | cancelled ctx reads 0 bytes |
| `TestFind` | dupes_test.go | grouping, sorting, size filter; same output at 1 and 4 workers |
| `TestFindHashErrorIsNotFatal` | dupes_test.go | one failing file doesn't stop the run |
| `TestFindSkipsChangedFiles` | dupes_test.go | changed files stay out of groups, aren't errors |
| `TestFindRealFileChangedAfterWalk` | dupes_test.go | real walk + real hasher catch an edit |
| `TestFindOneHasherPerWorker` | dupes_test.go | factory called once per worker, not per file |
| `TestFindCancelStopsAndLeaksNothing` | dupes_test.go | cancel through `Find` leaks nothing |
| `TestWastedBytes` | dupes_test.go | waste = size × (copies − 1) |
| `TestSplitCoversInputExactly` | chunk_test.go | chunks reassemble the input exactly, no gaps or overlaps, sizes 0 to 3 MiB |
| `TestCDCChunkSizesWithinBounds` | chunk_test.go | every chunk in [min, max]; average near target |
| `TestSplitIgnoresReadSizes` | chunk_test.go | same boundaries whether bytes arrive 1 at a time, in halves, or whole |
| `TestInsertOneByte` | chunk_test.go | after a 1-byte insert: FastCDC reuses 99.8%, fixed 0% (start) / 49.9% (middle) |
| `TestParamsValidate` | chunk_test.go | bad min / avg / max rejected |
| `TestEmitErrorStopsSplit` | chunk_test.go | an error from the callback (e.g. ctx) stops the split |
| `TestGolden` | golden_test.go | Gear table and chunk boundaries unchanged (format freeze) |
| `TestMeasureRanksTheThreeLevels` | chunkstat_test.go | FastCDC > fixed > whole-file savings on a known tree |
| `TestMeasureSameResultAnyWorkerCount` | chunkstat_test.go | same report at 1 / 2 / 8 workers |
| `TestMeasureRejectsBadOptions` | chunkstat_test.go | bad mode, params or hash fail before work |
| `TestBytes` | units_test.go | human-readable sizes |
| `TestRecordRoundTripAndRejectsDamage` | segment_test.go | every single-bit flip and every truncation of a record is detected |
| `TestPutReadReopen` | segment_test.go | 100 records read back before and after reopen; Put after Close fails |
| `TestRotationAcrossSegments` | segment_test.go | records span many segments; Scan after reopen returns all, in order |
| `TestTornTailEveryCut` | segment_test.go | cut at every byte of the last record → 4 kept, next write lands at the cut |
| `TestGarbageTailIsTruncated` | segment_test.go | zeros after the end are cut off |
| `TestRecovery` | recover_test.go | 12 kinds of damage: what is kept, cut, reported; the second Open is quiet |
| `TestRecoveryIgnoresRecordsInsideChunks` | recover_test.go | records inside a damaged chunk aren't taken for the log's own |
| `TestOpenMakesFoundRecordsDurable` | recover_test.go | Open fsyncs what the checkpoint doesn't cover |
| `FuzzRecovery` | recover_test.go | any damaged byte costs exactly one record |
| `TestDamagedChunkHeals` | store damage_test.go | a damaged chunk is stored again, not deduplicated |
| `TestRebuildSkipsDamageInOldSegments` | store damage_test.go | lost checkpoint + bad byte: the store still opens |
| `TestGCAfterHealing` | store damage_test.go | GC waits until damaged chunks are stored again |
| `TestReadDetectsCorruption` | segment_test.go | Read and Scan return ErrCorrupt for a damaged record |
| `TestGroupCommitSharesFsyncs` | segment_test.go | 32 writers on a slow disk: far fewer fsyncs than Puts, all readable |
| `TestFsyncFailureIsSticky` | segment_test.go | after a failed fsync the log refuses work even when the disk "recovers" |
| `TestRejectsOversizedRecord` | segment_test.go | data over 64 MiB rejected |
| `TestCrashKeepsAcknowledgedRecords` | segment_test.go | child SIGKILLed mid-write, 5 rounds: every acked record reads back |
| `TestScanFromReplaysOnlyTheTail` | segment_test.go | ScanFrom returns exactly the records after a mark; bad positions rejected |
| `TestAddFirstWins` | index_test.go | a second Add of a fingerprint keeps the first location |
| `TestCheckpointRoundTrip` | index_test.go | 1000 entries and the position survive save/load; no .tmp left |
| `TestEmptyCheckpoint` | index_test.go | an empty index saves and loads |
| `TestMissingCheckpoint` | index_test.go | no file → ErrNoCheckpoint |
| `TestDamagedCheckpointDetected` | index_test.go | bit flips and truncations → ErrBadCheckpoint, never trusted |
| `TestStrayTempFileIgnored` | index_test.go | a crash mid-write leaves the old checkpoint loadable |
| `BenchmarkMemoryPerEntry` | index_test.go | RAM per index entry (~134 bytes) |
| `TestPutDedupesAndGet` | store_test.go | same bytes twice → one record; Get returns them; absent → ErrNotFound |
| `TestBatchDedupesWithinItself` | store_test.go | duplicates inside one batch written once |
| `TestNotVisibleBeforeCommit` | store_test.go | data before pointer: not indexed until durable |
| `TestReopenWithoutCheckpointRebuildsFromLog` | store_test.go | no checkpoint → full replay finds everything |
| `TestCheckpointThenReplayOnlyTheTail` | store_test.go | 300 from checkpoint + 20 replayed after a crash |
| `TestDamagedCheckpointFallsBackToFullRebuild` | store_test.go | bad checkpoint ignored, full replay |
| `TestCheckpointAheadOfLogIsIgnored` | store_test.go | checkpoint claiming lost log isn't trusted |
| `TestConcurrentBatches` | store_test.go | 16 writers, overlapping data, racing checkpoint: each chunk written and indexed exactly once |
| `TestGetDetectsWrongData` | store_test.go | a pointer to the wrong record is caught by re-hashing |
| `TestIngestJSONLogsTraceTheRun` | cmd/doppel main_test.go | every log line is JSON with one run_id; start → file → batch → checkpoint → finish all logged; report has the stage table |
| `TestIngestRejectsBadLogFlags` | cmd/doppel main_test.go | bad -log-level / -log-format exit 2 |
| `TestReingestAndVerify` | cmd/doppel main_test.go | second ingest writes nothing; verify passes |
| `TestIngestWritesProfiles` | cmd/doppel main_test.go | each profile flag writes a non-empty file and logs its path; finish log has runtime numbers |
| `TestLiveProfileServer` | cmd/doppel main_test.go | -pprof-addr starts the server and logs its URL |
| `TestStateFieldsRoundTrip` | scan_test.go | a State survives Fields → StateFromFields; Walk records the mode |
| `TestRoundTrip` | manifest_test.go | 50 entries survive encode/decode |
| `TestEmptyManifest` | manifest_test.go | a manifest with no files works |
| `TestDeterministic` | manifest_test.go | same entries → same bytes (what makes manifests dedupe) |
| `TestWriterRejectsUnsortedOrEmpty` | manifest_test.go | unsorted, duplicate or empty paths refused |
| `TestTruncationDetected` | manifest_test.go | every cut-off stream is ErrBad, never "complete" |
| `TestHugeCountsRejected` | manifest_test.go | an absurd chunk count is refused before allocating |
| `TestSaveListLatest` | snapshot_test.go | save, list, latest per root; time beats ID suffix; leftover .tmp ignored; bad IDs refused |
| `TestManifestThroughStore` | snapshot_test.go | 20,000-entry manifest through the store and back; identical manifest writes nothing |
| `TestIngestRestoreRoundTrip` | cmd/doppel restore_test.go | empty, small, multi-chunk, nested, executable files restore with same bytes, mode, mtime |
| `TestIncrementalSkipsUnchangedFiles` | cmd/doppel restore_test.go | 2nd run opens 0 files; after one edit, opens 1; -full opens all |
| `TestRestoreOlderSnapshot` | cmd/doppel restore_test.go | an older snapshot restores old content and deleted files |
| `TestRestoreOnlyPrefixAndNoOverwrite` | cmd/doppel restore_test.go | -only limits the set; existing files are not overwritten |
| `TestRestoreRejectsPathTraversal` | cmd/doppel restore_test.go | a manifest path ../escape.txt is refused; safe files still restored |
| `TestReadOnlySessionWritesNoCheckpoint` | store_test.go | reads leave the checkpoint untouched; a write rewrites it |
| `TestRestoreOnlyNoMatchExplains` | cmd/doppel restore_test.go | -only matching nothing exits 1 and lists the top-level names |
| `TestCrossedBatchesDoNotDeadlock` | inflight_test.go | A needs B's chunk and B needs A's: both commit, each chunk written once |
| `TestSharerMakesTheRecordDurableItself` | inflight_test.go | a batch sharing another's record fsyncs before success, even if the owner never commits |
| `TestOneJobPerStoreButStoresInParallel` | jobs_test.go | same store: in order; different stores: together |
| `TestFailureIsNotCancellation` | jobs_test.go | a failed job says failed, with its reason; a stopped one says canceled |
| `TestCancelQueuedAndRefuseGC` | jobs_test.go | a queued job can be stopped, a running GC can't |
| `TestDoubleSubmitRefused` | jobs_test.go | a double click starts one job |
| `TestProgressHistoryAndRestart` | jobs_test.go | progress parsed from logs; history survives; crashed jobs marked interrupted |
| `TestCloseInterruptsAndPanicIsContained` | jobs_test.go | shutdown marks jobs; a panic fails one job, not the server |
| `TestSlowSubscriberIsDropped` | jobs_test.go | a stuck browser tab can't block a job |
| `TestUIBackupAndRestore` | serve_test.go | whole flow over HTTP, restore elsewhere and in place |
| `TestUIRejectsBadRequests` | serve_test.go | store inside source, relative paths, non-stores refused with a clear message |
| `TestUIKeepsOtherSitesOut` | serve_test.go | no header, foreign Host, CORS preflight, non-loopback address all refused |
| `TestUIEventStream` | serve_test.go | a job's events reach the browser |
| `TestServeStopsCleanly` | serve_test.go | Ctrl-C ends the server |
| `TestMetricsFollowRealJobs` | cmd/doppel metrics_test.go | counters equal the jobs' own results; zero before the first event; a missing store is "down", not 0; no job ID in a label |
| `TestMetricsAddressServesOnlyMetrics` | cmd/doppel metrics_test.go | the extra port offers nothing but /metrics |
| `TestCoveredAndNot` | zips_test.go | stored and compressed zips covered; one extra file, or one changed byte, is not |
| `TestZipsDoNotCoverEachOther` | zips_test.go | two zips with the same photo and no copy outside: neither is covered |
| `TestDoubtMeansNotCovered` | zips_test.go | damaged, cut, locked and fake zips are never covered |
| `TestCheckSegment` | segment check_test.go | damage in data, name, length or start of a record: that record is reported, all others still found |
| `TestVerifyCountsAllDamage` | cmd/doppel verify_test.go | two flipped bytes: both counted, and the damage metric moves |
| `TestVerifyFindsLostSegment` | cmd/doppel verify_test.go | a deleted segment file fails verify |
| `TestCommandsRefuseMissingStore` | cmd/doppel verify_test.go | a mistyped path is an error, and no store is created |
| `TestLocationHasNoPadding` | segment check_test.go | an index entry stays small |
| `TestBackupThatLookedBeforeTheFlag` | store gc_concurrent_test.go | data is lost without GC's wait, and safe with it |
| `TestLateBackupRescues`, `TestClaimedChunkIsStoredAgain` | store gc_concurrent_test.go | prunable chunks are reused, claimed ones stored again, also over crashes |
| `TestUnfinishedBatchSurvivesGCAndCrash` | store gc_concurrent_test.go | records not indexed yet are not garbage, and not skipped by a checkpoint |
| `TestUseAgainstClaim` | index flags_test.go | for every chunk exactly one side wins |
| `TestEverythingAtOnce` | snapshot gc_stress_test.go | random backups, restores, forgets and GCs; every snapshot restores |
| `TestSpecMatchesRoutes` | api_test.go | openapi.json and the server list the same operations |
| `TestGCBetweenUploadAndSnapshot` | api_test.go | 409 names the deleted chunk; sending it again works |
| `TestSnapshotRefusesBadLists` | api_test.go | escaping paths, wrong sizes, cut-off lists: refused, no snapshot left |
| `TestTaskGoesToItsClientOnly` | clients_test.go | another client neither gets nor can report on a task; a repeated report counts once |
| `TestLostAnswersAndRestarts` | clients_test.go | a task whose answer was lost is sent again; one that a restarted agent forgot fails |
| `TestClientBackup` | agent_test.go | same path on two machines stays apart; the second backup reads nothing; restores exactly |
| `TestAgentKeepsToItsFolders` | agent_test.go | parent folders, `..` and symlinks don't lead out of `-allow` |
| `TestClientTokenOpensLittle` | agent_test.go | a client's token is refused everywhere else, and after its removal |
| `TestStopAClientBackup` | agent_test.go | Stop in the UI ends the push; a stopped agent fails the job with a reason |
| `TestPushAndRestore` | push_test.go | push through an unreliable server restores exactly; the second push sends 0 bytes |
| `TestParallelBackupsIntoOneStore` | parallel_test.go | 4 backups at once: no chunk stored twice, all restore exactly |
| `TestBackupsInParallelButNotPastAWaitingGC` | jobs_test.go | later backups queue behind a waiting GC |
| `TestLockIsFairAndCancelable` | shared_test.go | order of arrival; giving up leaves the lock usable |
| `TestTextFormat` | internal/metrics metrics_test.go | exact output, inclusive and cumulative buckets |
| `TestHostileLabelValues` | internal/metrics metrics_test.go | quotes, newlines and bad UTF-8 in a folder name can't break the scrape |
| `alerts_test.yml` | deploy/monitoring/prometheus | when each main alert fires, and when it must not (run by promtool) |
| `check.sh`, `render.js` | deploy/monitoring | real Prometheus and Grafana against a live doppel |
| `TestSecondOpenIsRefused` | store_test.go | a second Open of a locked store gets ErrLocked; Close releases |
| `TestSegmentsScanSegmentRemove` | segment_test.go | list, scan one segment, remove; active segment protected; gaps survive reopen |
| `TestSeal` | segment_test.go | Seal starts a new segment only when the active one has records |
| `TestDeleteAndReplace` | index_test.go | Delete; Replace only when the old location matches |
| `TestGCRemovesUnreferencedKeepsLive` | gc_test.go | half the chunks unmarked: freed, unindexed; live ones survive reopen with and without checkpoint |
| `TestGCDryRunChangesNothing` | gc_test.go | dry run measures, changes nothing |
| `TestGCRespectsMinGarbage` | gc_test.go | a mostly-live segment is left alone |
| `TestGCCollectsOrphans` | gc_test.go | an orphan copy of a live chunk is collected; the live copy stays |
| `TestGCWritesOnlyWhenNeeded` | gc_test.go | a GC with nothing to do writes nothing; one that works checkpoints once, not again on Close |
| `TestGCCrashAtEveryStep` | gc_test.go | crash after copy, repoint, checkpoint: reopen finds every live chunk; a second GC finishes |
| `TestForgetAndGC` | cmd/doppel restore_test.go | forget + gc end to end; latest restores exactly; forgotten snapshot gone; verify passes |
| `TestLoad` | corpus_test.go | title, lowercased metadata keys, body; non-.md ignored; sorted by ID |
| `TestLoadRejectsBadFiles` | corpus_test.go | missing title or bad metadata line is an error |
| `TestLoadRejectsDuplicateIDs` | corpus_test.go | two files with one ID rejected |
| `TestShippedCorpusLoads` | corpus_test.go | the shipped test corpus always parses |
| `TestTokenize` | bm25_test.go | lowercasing, stopwords, keeps `vmkernel.log` and `io_timeout` whole, keeps "no" |
| `TestSearchRanksRareTermsFirst` | bm25_test.go | a rare word outweighs a repeated common word; no-overlap docs not returned |
| `TestSearchPenalisesLongDocuments` | bm25_test.go | length normalisation (b) works |
| `TestSearchNoOverlapReturnsNothing` | bm25_test.go | no fake hits |
| `TestSearchIsDeterministic` | bm25_test.go | ties always in the same order |
| `TestRunMetrics` | evalset_test.go | recall@1/3/5 and MRR computed exactly on a hand-checked case |
| `TestLoad` | evalset_test.go | JSONL with comments and blank lines |
| `TestLoadRejectsIncompleteCases` | evalset_test.go | a question without answers rejected |
| `TestShippedEvalsReferenceRealDocs` | evalset_test.go | every ID in the eval set exists (a typo can't pose as a miss) |
| `BenchmarkFind` | dupes_test.go | whole-file throughput at 1 / 2 / 4 / 8 workers |
| `BenchmarkHasherReuse` | hashing_test.go | allocations per hash with a reused buffer |
| `BenchmarkAlgorithms` | hashing_test.go | SHA-256 vs BLAKE3, same file |
| `BenchmarkSplit` | chunk_test.go | FastCDC vs fixed splitting speed |
| `TestDocsMatchTheCode` | docs_test.go | the package diagram has exactly the real imports; every source file and script is in this map |
