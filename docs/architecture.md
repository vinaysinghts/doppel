# doppel architecture

Updated every week with the code. Each section says what is **built** and what is
**planned**, so the diagrams never describe code that doesn't exist.
For function-level detail (every file, every function, line links), see
[code-map.md](code-map.md).

| Week | What changed in the architecture |
| --- | --- |
| 4 | The page notices a silent event stream and asks for the news itself |
| 4 | Clients: `doppel agent`, one token per machine, backups grouped by machine (ADR 0029); containers that play laptops (`deploy/clients`) |
| 4 | Container image, Helm chart, tokens, probes; a codespace that runs all of it (ADR 0028) |
| 4 | `push` sends only changed files (ADR 0027); health and trends in the UI (ADR 0026); practice mode with faults (ADR 0025); recovery skips damage (ADR 0024); logs and viewer (ADR 0023) |
| 4 | HTTP API with an OpenAPI contract, jobs side by side on one shared store; metrics, alerts and dashboard (ADR 0017 and later) |
| 3 | Web UI: `doppel serve`, a job queue per store around the CLI commands (`internal/jobs`), live over SSE (ADR 0016) |
| 3 | In-flight table: concurrent writers share one record per new chunk, no waiting (`store.claim`, ADR 0015) |
| 3 | Garbage collection: mark (every snapshot) and sweep, crash-safe segment compaction, store lock (`flock`), `doppel forget` and `gc`; verify checks restorability (ADR 0014) |
| 3 | Backups: manifests stored as chunks (`internal/manifest`), snapshot file as commit point (`internal/snapshot`), incremental ingest skips unchanged files, `doppel restore` and `snapshots` (ADR 0013) |
| 3 | Profiling: `-cpuprofile -memprofile -blockprofile -mutexprofile -trace -pprof-addr` on every `doppel` command, logged; runtime health in progress logs (ADR 0012) |
| 3 | Observability: structured logs (`log/slog`, text or JSON, `run_id`), progress, slow-file warnings, per-stage timing report in `doppel ingest`; store takes an injected logger (ADR 0011) |
| 3 | Storage engine step 2: in-memory index with checkpoint + log replay (`internal/index`), `internal/store` dedupes on write, `cmd/doppel` ingest / stats / verify (ADR 0010) |
| 3 | Storage engine step 1: append-only segment log (`internal/segment`) with CRC32C records, group commit, torn-tail recovery; `segbench` measures durable writes (ADR 0009) |
| AI-1 | Triage assistant retrieval: `internal/corpus`, BM25 in `internal/search`, `internal/evalset`, `cmd/triage` (ADR 0008) |
| 2 | FastCDC chunking (`internal/chunk`), `chunkstat` measures whole-file vs chunk dedupe; worker pool extracted to generic `pool.Run`; change checks shared via `scan.OpenStable` (ADR 0007) |
| 2 | Hash algorithm is pluggable via `hash.Hash`: `-hash sha256|blake3`, fixed per run and reported in output (ADR 0006) |
| 2 | Walk records each file's State; the hasher re-checks it via fstat before and after reading and skips files that changed (ADR 0005) |
| 2 | Hashing runs on a worker pool (fan-out/fan-in) with one reusable buffer per worker; Ctrl-C cancels via `context` |
| 2 | Walk skips extra paths to the same (device, inode): hardlinks excluded before hashing |
| 1 | `dupfind`: single-threaded walk → size filter → SHA-256 → group |

---

## 1. The whole platform

Built parts are solid; planned parts are dashed and grey. How the parts are started,
and in which containers, is in [section 23](#23-how-it-runs-processes-and-containers).

```mermaid
flowchart LR
    user["You, in a browser"]
    subgraph client["another machine"]
        agent["doppel agent"] --> push["doppel push<br/>FastCDC chunking"]
    end
    subgraph server["doppel serve"]
        ui["UI and jobs"]
        api["REST API /v1"]
        store["Storage engine<br/>log, index, snapshots, GC"]
        met["/metrics"]
    end
    disk[("disk")]
    prom["Prometheus"]
    graf["Grafana"]
    triage["cmd/triage<br/>keyword search + evals"]
    llm["Embeddings, LLM"]
    repl["Second copy<br/>of the store"]

    user --> ui
    agent -- "asks for work" --> api
    push -- "missing chunks" --> api
    ui --> store
    api --> store
    store --> disk
    prom -- "reads" --> met
    graf --> prom
    triage --> llm
    store --> repl

    classDef built fill:#E1F5EE,stroke:#0F6E56,color:#085041
    classDef planned fill:#EFEFEF,stroke:#878787,color:#444444,stroke-dasharray:4 3
    class agent,push,ui,api,store,met,prom,graf,triage built
    class llm,repl planned
```

`dupfind`, `chunkstat` and `segbench` are separate small programs from the first weeks.
Restoring to a client, TLS and a message queue are not built either.

---

## 2. Packages and who imports whom

Imports point one way only, from commands down to small leaf packages.
`TestDocsMatchTheCode` compares these arrows with the code, so they can't go stale.

The server and its commands:

```mermaid
flowchart TD
    doppelcmd["cmd/doppel<br/>all commands, UI"]
    apipkg["internal/api<br/>REST API /v1"]
    chunkpkg["internal/chunk<br/>FastCDC, fixed"]
    clientspkg["internal/clients<br/>machines, tokens, tasks"]
    faultspkg["internal/faults<br/>errors on purpose"]
    indexpkg["internal/index<br/>map + checkpoint"]
    jobspkg["internal/jobs<br/>job queues"]
    manifestpkg["internal/manifest<br/>sorted file list"]
    metricspkg["internal/metrics<br/>Prometheus format"]
    poolpkg["internal/pool<br/>generic workers"]
    practicepkg["internal/practice<br/>which stores may break"]
    runlogpkg["internal/runlog<br/>a log file per run"]
    scanpkg["internal/scan<br/>walk, file state"]
    segmentpkg["internal/segment<br/>append-only log"]
    sharedpkg["internal/shared<br/>one open store, many users"]
    snapshotpkg["internal/snapshot<br/>commit point"]
    storepkg["internal/store<br/>dedupe on write, GC"]
    unitspkg["internal/units"]
    doppelcmd --> apipkg
    doppelcmd --> chunkpkg
    doppelcmd --> clientspkg
    doppelcmd --> faultspkg
    doppelcmd --> jobspkg
    doppelcmd --> manifestpkg
    doppelcmd --> metricspkg
    doppelcmd --> poolpkg
    doppelcmd --> practicepkg
    doppelcmd --> runlogpkg
    doppelcmd --> scanpkg
    doppelcmd --> segmentpkg
    doppelcmd --> sharedpkg
    doppelcmd --> snapshotpkg
    doppelcmd --> storepkg
    doppelcmd --> unitspkg
    apipkg --> chunkpkg
    apipkg --> clientspkg
    apipkg --> faultspkg
    apipkg --> indexpkg
    apipkg --> manifestpkg
    apipkg --> practicepkg
    apipkg --> segmentpkg
    apipkg --> sharedpkg
    apipkg --> snapshotpkg
    apipkg --> storepkg
    indexpkg --> faultspkg
    indexpkg --> segmentpkg
    manifestpkg --> segmentpkg
    practicepkg --> snapshotpkg
    segmentpkg --> faultspkg
    sharedpkg --> storepkg
    snapshotpkg --> chunkpkg
    snapshotpkg --> faultspkg
    snapshotpkg --> manifestpkg
    snapshotpkg --> segmentpkg
    snapshotpkg --> storepkg
    storepkg --> indexpkg
    storepkg --> segmentpkg
```

The other programs. `dupes` never imports `hashing`: `main` passes the hash function in,
so tests can swap it for a fake.

```mermaid
flowchart TD
    chunkstatcmd["cmd/chunkstat"]
    dupfindcmd["cmd/dupfind"]
    segbenchcmd["cmd/segbench"]
    triagecmd["cmd/triage"]
    chunkpkg["internal/chunk<br/>FastCDC, fixed"]
    chunkstatpkg["internal/chunkstat"]
    corpuspkg["internal/corpus"]
    dupespkg["internal/dupes"]
    evalsetpkg["internal/evalset"]
    hashingpkg["internal/hashing"]
    poolpkg["internal/pool<br/>generic workers"]
    runlogpkg["internal/runlog<br/>a log file per run"]
    scanpkg["internal/scan<br/>walk, file state"]
    searchpkg["internal/search<br/>BM25"]
    segmentpkg["internal/segment<br/>append-only log"]
    unitspkg["internal/units"]
    zipspkg["internal/zips"]
    chunkstatcmd --> chunkpkg
    chunkstatcmd --> chunkstatpkg
    chunkstatcmd --> hashingpkg
    chunkstatcmd --> scanpkg
    chunkstatcmd --> unitspkg
    dupfindcmd --> dupespkg
    dupfindcmd --> hashingpkg
    dupfindcmd --> scanpkg
    dupfindcmd --> unitspkg
    dupfindcmd --> zipspkg
    segbenchcmd --> segmentpkg
    triagecmd --> corpuspkg
    triagecmd --> evalsetpkg
    triagecmd --> runlogpkg
    triagecmd --> searchpkg
    chunkstatpkg --> chunkpkg
    chunkstatpkg --> hashingpkg
    chunkstatpkg --> poolpkg
    chunkstatpkg --> scanpkg
    dupespkg --> poolpkg
    dupespkg --> scanpkg
    hashingpkg --> scanpkg
    zipspkg --> hashingpkg
    zipspkg --> poolpkg
    zipspkg --> scanpkg
```

---

## 3. Data flow and the type at each stage

The types are the contract between stages. Each stage shrinks the data before the
expensive step (reading file contents).

```mermaid
flowchart TD
    root["Root folder (string)"]
    walk["scan.Walk<br/>WalkDir, regular files only, size >= min<br/>skip extra hardlinks (week 2)"]
    files["[]scan.File<br/>Path + Size + State<br/>(size, mtime, ctime, inode)"]
    bysize["dupes.BySize<br/>drop sizes held by one file"]
    cands["map[int64][]scan.File<br/>flattened to chan scan.File (jobs)"]
    hash["N workers, each with its own Hasher<br/>SHA-256, 1 MiB buffer reused (week 2)"]
    byhash["chan hashResult → map[groupKey][]string<br/>(size, hash) → paths, one writer"]
    groups["[]dupes.Group<br/>sorted by wasted bytes"]
    out["Text or JSON + Stats"]

    root --> walk --> files --> bysize --> cands --> hash --> byhash --> groups --> out
```

**Real run (Downloads folder, 14 Dec 2026):** 10,575 files → 8,262 candidates (78%)
→ 122.4 GiB hashed in ~78 s (~1.6 GB/s, likely one CPU core saturated) → 1,943
groups. The walk took 0.24 s; hashing is the whole cost.

---

## 4. Concurrency: fan-out / fan-in (week 2)

Implemented once in `internal/pool` (`pool.Run`) and used by both `dupes` and
`chunkstat`. Four kinds of goroutine. Only the collector writes shared state, so there is
no mutex anywhere. See [ADR 0004](decisions/0004-worker-pool-and-buffer-reuse.md).

```mermaid
flowchart LR
    prod["Producer<br/>sends candidates<br/>closes jobs when done<br/>or on ctx.Done()"]
    jobs[("jobs<br/>chan scan.File<br/>unbuffered")]
    w1["Worker 1<br/>own Hasher + 1 MiB buffer"]
    w2["Worker 2<br/>own Hasher + 1 MiB buffer"]
    wn["Worker N<br/>own Hasher + 1 MiB buffer"]
    res[("results<br/>chan hashResult<br/>buffer N")]
    closer["Closer<br/>wg.Wait() then close(results)"]
    coll["Collector (Find itself)<br/>single writer:<br/>byKey map + Stats"]

    prod --> jobs
    jobs --> w1 & w2 & wn
    w1 & w2 & wn --> res
    res --> coll
    closer -. "close after all<br/>workers exit" .-> res
```

## 5. One run, call by call (week 2)

```mermaid
sequenceDiagram
    participant M as main / run()
    participant S as scan.Walk
    participant F as dupes.Find (collector)
    participant P as producer
    participant W as workers x N
    participant H as Hasher.File

    M->>M: ctx = signal.NotifyContext(Ctrl-C)
    M->>S: Walk(root, MinSize)
    S-->>M: Files, Errors, Hardlinks ignored
    M->>F: Find(ctx, files, Workers, NewHash)
    F->>F: BySize, flatten candidates
    F->>P: start producer
    F->>W: start N workers (each calls NewHash once)
    par for every candidate
        P->>W: jobs <- file
        W->>H: File(ctx, file)
        H->>H: fstat at open == walk State? else ErrChanged
        loop every 1 MiB read
            H->>H: check ctx.Err(), then read and hash
        end
        H->>H: fstat again, bytes == size? else ErrChanged
        H-->>W: sum, bytes, err
        W-->>F: results <- hashResult
    end
    Note over W,F: all workers exit, closer closes results
    F->>F: group by (size, hash), sort paths and groups
    F-->>M: Result, ctx.Err()
    M->>M: print, or exit 130 if interrupted
```

---

## 6. Which errors stop the run

```mermaid
flowchart TD
    e["Error happens"]
    where{"Where?"}
    fatal["Return error, exit 1<br/>(root missing or unreadable)"]
    record["Append to Errors, keep going<br/>(permission denied, file vanished,<br/>read failed mid-hash)"]
    report["Shown as 'N skipped'<br/>listed with -v"]

    e --> where
    cancel["Ctrl-C: context.Canceled<br/>not recorded per file;<br/>print partial counts, exit 130"]
    where -- "root folder" --> fatal
    where -- "any other file or folder" --> record --> report
    changed["File changed during scan<br/>(scan.ErrChanged)<br/>left out of groups, listed separately"]
    where -- "cancellation" --> cancel
    where -- "state mismatch" --> changed
```

---

## 7. Memory and I/O

Week 1 allocated a new 1 MiB buffer per file: 1.08 GB allocated to hash 64 MB.
Week 2 gives each worker one buffer for its lifetime. Same machine, same data:
**627 ms → 68 ms with one worker (reuse alone), 33 ms with 4 workers;
allocation 1.08 GB → 1.7 MB.**

```mermaid
flowchart LR
    subgraph before["Week 1"]
        f1["file 1"] --> b1["new 1 MiB buffer"] --> g1["garbage"]
        f2["file 2"] --> b2["new 1 MiB buffer"] --> g2["garbage"]
        f3["file N"] --> b3["new 1 MiB buffer"] --> g3["garbage"]
    end
    subgraph after["Week 2 (built)"]
        a1["file 1"] --> wk1["worker 1 buffer"]
        a3["file 3"] --> wk1
        a2["file 2"] --> wk2["worker 2 buffer"]
        a4["file N"] --> wk2
    end
```

Peak buffer memory is now workers × 1 MiB, independent of file count.
Real folder (122.4 GiB, warm cache): 1 worker 52.7 s, 4 workers 14.8 s,
8 workers 10.0 s, 18 workers 10.0 s. Throughput flattens at ~13 GB/s from 8
workers: past that point the CPU is no longer the bottleneck. Cold-cache run
pending to locate the SSD ceiling.

---

## 8. Chunking: FastCDC and chunkstat (week 2)

Each worker reads a file once. The splitter cuts it into chunks; each chunk is
fingerprinted; the file's fingerprint is the hash of its ordered chunk
fingerprints (each byte hashed once). The collector counts unique files and
unique chunks. See [ADR 0007](decisions/0007-fastcdc-content-defined-chunking.md).

```mermaid
flowchart LR
    file["File<br/>scan.OpenStable"]
    split["Splitter.Split<br/>buffer = max chunk size<br/>refilled to full before each cut"]
    cut{"FastCDC cut<br/>skip first min bytes,<br/>strict mask until avg,<br/>loose mask until max"}
    chash["chunk hash<br/>sha256 or blake3"]
    refs["manifest<br/>ordered [digest, size]"]
    fhash["file hash =<br/>hash of chunk digests"]
    check["Stable.Check<br/>changed? skip file"]
    coll["collector (single writer)<br/>seen files, seen chunks<br/>stored bytes per level"]

    file --> split --> cut --> chash --> refs --> fhash --> check --> coll
```

**Why content-defined:** one byte inserted at the start of a 4 MiB file kept
99.8% of FastCDC chunks and 0% of fixed-size chunks (`TestInsertOneByte`).

**What it measured so far:** synthetic tree 33% / 43% / 66% saved (whole-file /
fixed / FastCDC); Go install folder 1.2% / 2.6% / 5.3%. Downloads folder pending.

---

## 9. Triage assistant (AI track)

Retrieval first, measured from day one ([ADR 0008](decisions/0008-triage-assistant-retrieval.md)).
Solid boxes are built; dashed are next.

```mermaid
flowchart LR
    docs["Incident and runbook .md files<br/>corpus.Load"]
    bm25["BM25 inverted index<br/>search.NewBM25"]
    emb["Embeddings + vector index"]
    hybrid["Hybrid merge<br/>reciprocal rank fusion"]
    llm["LLM answer<br/>cites document IDs,<br/>says 'no match' if unsure"]
    tools["Tools: search_incidents,<br/>get_document, search_logs"]
    evals["Eval set<br/>recall@k, MRR"]

    docs --> bm25 --> hybrid --> llm
    docs -.-> emb -.-> hybrid
    llm -.-> tools
    evals -. "judges every change" .-> hybrid

    classDef planned fill:#EFEFEF,stroke:#878787,color:#444444,stroke-dasharray:4 3
    class emb,hybrid,llm,tools planned
```

First result: recall@3 100% on 14 synthetic documents, which means the test
is too easy. Next: distractors, then embeddings.

---

## 10. Storage engine: the segment log (week 3)

Data half of the store ([ADR 0009](decisions/0009-segment-log-and-durability.md)).
The index (next) maps fingerprint → Location and is written only after the
data is durable.

```mermaid
flowchart LR
    subgraph writers["concurrent Put callers"]
        p1["Put A"]
        p2["Put B"]
        p3["Put C"]
    end
    app["append under mu<br/>WriteAt at size<br/>page cache only"]
    leader["syncTo: queue on syncMu<br/>leader fsyncs up to 'written'<br/>followers find durable ≥ pos"]
    disk[("seg-00000001.log (sealed)<br/>seg-00000002.log (active)")]
    idx["index entry<br/>(next step)"]

    p1 --> app
    p2 --> app
    p3 --> app
    app --> leader --> disk
    leader -. "ack, then" .-> idx

    classDef planned fill:#EFEFEF,stroke:#878787,color:#444444,stroke-dasharray:4 3
    class idx planned
```

Record: `magic | length | CRC32C | fingerprint(32) | data`.

```mermaid
flowchart TD
    open["Open(dir)"] --> list["list seg-*.log, open all"]
    list --> last["scan the last segment record by record"]
    last --> ok{"all valid?"}
    ok -- yes --> ready["ready"]
    ok -- no --> after{"valid records<br/>after the bad one?"}
    after -- yes --> skip["skip the bad range,<br/>keep the rest"]
    after -- no --> mark{"before the checkpoint's<br/>position?"}
    mark -- "no: unfinished write" --> cut["cut it off"] --> sync
    mark -- "yes: damage" --> skip
    skip --> next["fsync, start a new segment,<br/>drop those chunks from the index"] --> ready
    sync["fsync"] --> ready
```

| Event | What protects us |
| --- | --- |
| Power cut mid-record | CRC fails → truncated on Open; the record was never acked |
| New segment file lost | directory fsynced at creation |
| fsync fails (EIO) | log poisoned until reopen (fsyncgate) |
| Bit rot in a record | CRC check on every Read → ErrCorrupt; recovery and rebuild skip it and keep the others (ADR 0024) |
| Crash between data and index | orphan chunk, later GC; never a dangling pointer |

---

## 11. Index and store: dedupe on write (week 3)

[ADR 0010](decisions/0010-index-checkpoint-and-store.md). The log is the
truth; the index is a cache of it that can always be rebuilt.

```mermaid
flowchart LR
    file["one file"] --> cdc["FastCDC<br/>4/16/128 KiB"]
    cdc --> add["Batch.Add<br/>SHA-256"]
    add --> q{"in index or<br/>in this batch?"}
    q -- yes --> dup["count as dup,<br/>write nothing"]
    q -- no --> cl{"in flight in<br/>another batch?<br/>(claim, one lock)"}
    cl -- "yes: reuse its location" --> commit
    cl -- no --> app["log.Append + register<br/>(page cache)"]
    app --> commit["Batch.Commit:<br/>1 fsync per file"]
    commit --> idx["index.Add<br/>then unregister"]
```

```mermaid
flowchart TD
    open["store.Open"] --> logrec["segment.Open<br/>(unfinished write cut, damage skipped)"]
    logrec --> ck{"index.ckpt<br/>valid?"}
    ck -- yes --> load["load entries"] --> tail["ScanFrom(covers):<br/>replay only newer records"]
    ck -- "missing or damaged" --> full["Scan from the start"]
    tail -- "position not in log" --> full
    tail --> ready["ready"]
    full --> ready
```

Checkpoint write: `.tmp` → fsync → rename → fsync dir. Barrier: batches hold
it shared; Checkpoint takes it exclusively to read the log end and copy
entries, so no record falls between the checkpoint and the replay.

---

## 12. Snapshots, incremental ingest and restore

[ADR 0013](decisions/0013-manifests-snapshots-incremental.md).

```mermaid
flowchart TD
    walk["walk: size, mtime, ctime,<br/>inode, mode (no open)"] --> cmp{"same as previous<br/>snapshot's entry?<br/>chunks still stored?"}
    cmp -- yes --> reuse["reuse entry<br/>(file not opened)"]
    cmp -- no --> read["open, FastCDC, Batch:<br/>1 fsync per file"]
    reuse --> list["entries, sorted by path"]
    read --> list
    list --> mf["manifest stream<br/>→ FastCDC → store<br/>(dedupes like data)"]
    mf --> snap["snapshots/ID.json<br/>tmp → fsync → rename → fsync dir<br/>= commit point"]
```

```mermaid
flowchart LR
    s["snapshot JSON"] --> m["manifest chunks<br/>store.Get, verified"]
    m --> e["entry: path, mode,<br/>mtime, chunk list"]
    e --> chk{"filepath.IsLocal?"}
    chk -- no --> skip["refuse, log"]
    chk -- yes --> w["write chunks to<br/>path.doppel-tmp"]
    w --> fin["size check, chmod,<br/>chtimes, rename"]
```

---

### From a file name to bytes on disk

Three lookups, each by hash, none by file name after the first:

```mermaid
flowchart LR
  name["photos/a.jpg"] --> snap["snapshots/ID.json<br/>hashes of the manifest's chunks"]
  snap --> man["manifest entry<br/>a.jpg: hash 1, hash 2, hash 3"]
  man --> idx["index, in memory<br/>hash 2 → segment 7, offset 48,120, length 16,310"]
  idx --> read["ReadAt(seg-00000007.log, 48,120)<br/>44 + 16,310 bytes"]
  read --> check["check CRC and SHA-256"] --> out["append to a.jpg"]
```

Step by step with code: [code-map.md, section 3f](code-map.md).

## 13. Garbage collection

[ADR 0014](decisions/0014-garbage-collection.md). `flock` on `store/lock`
keeps ingest and GC from running at the same time.

```mermaid
flowchart TD
    mark["mark: read every snapshot's manifest<br/>→ set of needed fingerprints<br/>(abort if any is unreadable)"] --> scan["scan each segment:<br/>live = marked AND index points here"]
    scan --> pick{"garbage ≥ min-garbage?"}
    pick -- no --> keep["leave it<br/>(none chosen: write nothing)"]
    pick -- yes --> seal["0. seal it if active"]
    seal --> copy["1. copy live records to the log end"]
    copy --> sync["2. fsync"]
    sync --> repoint["3. index: compare-and-swap to new location;<br/>drop unmarked entries"]
    repoint --> ck["4. checkpoint"]
    ck --> rm["5. delete old segments, fsync dir"]
```

A crash before step 4 leaves extra copies; after it, only garbage. Never a
pointer to missing data.

---

## 14. Web UI and jobs

[ADR 0016](decisions/0016-web-ui-and-job-queue.md).

```mermaid
flowchart LR
    page["page<br/>(embedded HTML, CSS, JS)"] -- "POST /api/runs" --> guard["guard: loopback Host,<br/>X-Doppel header"]
    guard --> val["validate paths"] --> q["jobs.Manager<br/>one queue per store"]
    q --> cmd["ingest / restore / gc /<br/>verify / forget<br/>(same code as the CLI)"]
    cmd --> store[("store, opened once<br/>and shared by all jobs")]
    cmd -- "stdout + JSON logs" --> q
    q -- "SSE: run, line, sample, state,<br/>ping every 5 s" --> page
    q --> hist[("history<br/>runs/*.json")]
    page -- "GET /api/state, after a state event;<br/>every 2 s if the stream is silent" --> ro["sizes, snapshots, checkpoint header<br/>(no lock needed)"]
```

---

## 15. Metrics

[ADR 0017](decisions/0017-prometheus-metrics.md).

```mermaid
flowchart LR
    job["running job"] -- "JobProgress, JobFinished" --> ev["counters, histograms<br/>(in memory)"]
    fs["Batch.Commit"] -- "ObserveFsync" --> ev
    req["HTTP requests"] -- "measure" --> ev
    ev --> reg["metrics.Registry"]
    disk[("store on disk:<br/>segments, snapshots")] -- "read at scrape time" --> reg
    reg --> ui["127.0.0.1:7420/metrics<br/>(guarded, loopback names)"]
    reg --> ext["-metrics-addr<br/>(only /metrics)"]
    ext -- "pull every 10 s" --> prom["Prometheus<br/>alert rules"]
    prom -- "PromQL" --> graf["Grafana dashboard"]
```

---

## 16. HTTP API and parallel jobs

[ADR 0020](decisions/0020-parallel-jobs.md), [ADR 0021](decisions/0021-rest-api.md).

```mermaid
sequenceDiagram
    participant C as doppel push
    participant S as server
    participant G as GC
    C->>C: cut files into chunks, hash them
    C->>S: which of these are missing?
    S-->>C: these 12
    C->>S: 12 chunks in one request
    S->>S: hash each, append, one fsync
    S-->>C: their names
    opt GC runs now
        G->>S: nothing refers to the 12 yet: delete
    end
    C->>S: file list
    S->>S: every chunk present?
    alt some are gone
        S-->>C: 409 and which ones
        C->>S: send them, then the list again
    end
    S-->>C: 201, snapshot saved
```

```mermaid
flowchart LR
    q["job queue"] -- "backup, restore" --> t
    q -- "gc, verify" --> a
    api["API requests"] --> t
    subgraph sh["shared.Stores"]
        t["together"] --> l["lock, in order of arrival"]
        a["alone"] --> l
        l --> st[("one open store")]
        sl["one worker slot per CPU,<br/>shared by all jobs"]
    end
```

---

### Pushing a folder again

[ADR 0027](decisions/0027-push-skips-unchanged.md).

```mermaid
sequenceDiagram
    participant C as push
    participant S as server
    C->>S: compare: names, sizes, dates (no hashes)
    Note over S: merge join with the last manifest,<br/>and is every chunk still here?
    S-->>C: read files 5 and 812
    C->>S: missing chunks of those two
    C->>S: new snapshot: base, "same" for the rest
    Note over S: checks metadata and chunks again
    S-->>C: 201
```

## 17. The life of a chunk

[ADR 0022](decisions/0022-concurrent-gc.md).

```mermaid
stateDiagram-v2
    [*] --> Live: stored
    Live --> Prunable: GC, no snapshot uses it (flag 1)
    Prunable --> Live: a backup needs it, or its segment is kept
    Prunable --> Claimed: GC, after waiting for earlier jobs (flags 1+2)
    Claimed --> [*]: segment rewritten and deleted
    Claimed --> Live: GC canceled or crashed
    note right of Claimed
        A backup that needs it now
        stores a new copy.
    end note
```

```mermaid
sequenceDiagram
    participant A as backup A (running)
    participant G as GC
    participant B as backup B (later)
    A->>A: finds chunk X, unflagged
    G->>G: mark: flag all unused chunks, X too
    Note over G: wait for A, not for B
    B->>B: finds chunk Y flagged, takes it back
    A->>G: snapshot saved, uses X
    G->>G: re-check: X is live again
    G->>G: claim the rest, copy live data, delete segments
```

---

## 18. Logs, test data and the viewer

[ADR 0023](decisions/0023-logs-test-data-viewer.md).

```mermaid
flowchart LR
  cmd[doppel command] --> H[runlog handler]
  srv[doppel serve] --> H
  H --> term[terminal]
  H --> day[("doppel-DATE.jsonl")]
  day --> logs[doppel logs]
  day --> tri[triage logs]
  tri --> inc[(incidents)]
  logs --> zip[bundle.zip]
```

What the viewer reads for each question:

```mermaid
flowchart LR
  tree[folder list] --> man[manifest]
  layout[a file's chunks] --> man
  layout --> idx[index: segment and offset]
  users[who uses a chunk] --> all[every manifest]
  segs[segment map] --> idx
  segs --> files[segment file sizes]
```

## 19. Practice mode and faults

[ADR 0025](decisions/0025-practice-and-faults.md).

```mermaid
flowchart LR
  ui[Practice panel] --> arm["POST /v1/stores/ID/faults"]
  arm --> gate{"-practice, and<br/>only test data?"}
  gate -- no --> no[403]
  gate -- yes --> rules[("armed rules")]
  job[backup, restore, GC] --> hit{"faults.Hit<br/>at 6 points"}
  rules --> hit
  hit -- "nothing armed" --> disk[(disk)]
  hit -- armed --> bad["error, delay, torn write,<br/>flipped bit, kill"]
```

## 20. Health and trends

[ADR 0026](decisions/0026-health-in-the-ui.md).

```mermaid
flowchart LR
  st["readState:<br/>stores, snapshots, jobs"] --> chk[checkHealth] --> line[health line and panel]
  st --> met["/metrics"] --> prom[Prometheus] --> alert[alerts]
  prom --> graf[Grafana]
  lim["limits: 7 d, 30 d, 10 GiB, 0.5 s"] -. "same, tested" .-> chk
  lim -.-> alert
  st -- "hourly, and after each job" --> tr[("trend.jsonl")] --> charts[trend charts]
```

## 21. In a Kubernetes cluster

[ADR 0028](decisions/0028-kubernetes.md).

```mermaid
flowchart LR
  subgraph ns["namespace: restricted pods only"]
    cron[CronJob<br/>every night] --> pod[backup pod<br/>doppel push]
    src[("application volume<br/>read-only")] --> pod
    pod -- "token, port 7420" --> svc[Service]
    svc --> srv["doppel-0<br/>StatefulSet, 1 replica"]
    srv --> vol[("volume: store,<br/>job history, logs")]
    sec[Secret: token] -.-> pod
    sec -.-> srv
    prom[Prometheus] -- "port 7421" --> svc
  end
  you[you] -- "kubectl port-forward" --> svc
```

What happens when the pod is stopped or lost:

```mermaid
sequenceDiagram
  participant K as Kubernetes
  participant P as doppel-0
  participant C as backup pod
  alt stop (upgrade, node drain)
    K->>P: SIGTERM
    P->>P: not ready, finish requests, checkpoint
  else node or pod lost
    K--xP: gone, says nothing
    C->>C: silence noticed after about 11 s
  end
  K->>P: new pod, same volume
  P->>P: recovery (ADR 0024)
  C->>P: tries again: "which chunks do you lack?"
  Note over C,P: chunks have content addresses,<br/>so sending one twice is harmless
```

## 22. Clients and agents

Why: [ADR 0029](decisions/0029-clients-and-agents.md).

```mermaid
flowchart LR
  subgraph laptop["client: my-laptop"]
    A["doppel agent<br/>-allow ~/Documents"] --> P["push"]
    F[("files")] --> P
  end
  subgraph server["doppel serve"]
    G["admitClients<br/>token → name"] --> API["/v1"]
    API <--> H["clients.Hub<br/>tasks per client"]
    J["jobs.Manager"] -->|remote-backup| H
    UI["UI"] --> J
    UI -->|browse| H
    API --> S[("store<br/>log segments")]
  end
  A -- "anything for me?" --> G
  P -- "chunks, file list" --> G
```

Every arrow between the two machines starts at the client.

```mermaid
sequenceDiagram
  participant U as Browser
  participant S as Server
  participant A as Agent
  A->>S: next task? running: []
  Note over S: holds the question open
  U->>S: back up ~/Documents of my-laptop
  S-->>A: task 7: backup
  A->>S: next task? running: [7]
  loop while push runs
    A->>S: chunks
    A->>S: report 1, 2, 3 …
    S-->>A: go on, or stop
    S-->>U: progress
  end
  A->>S: snapshot (client = name of the token)
  A->>S: last report, exit 0
```

## 23. How it runs: processes and containers

There is **one program**, `doppel`. The first word after it decides its role: `serve`,
`agent` or `push`. The same program runs in all three setups below.

### On your laptop: no containers needed

```mermaid
flowchart LR
  b["browser"] -- "127.0.0.1:7420" --> s["doppel serve<br/>a process"]
  a["doppel agent<br/>a process, optional"] -- "127.0.0.1:7420" --> s
  s --> d[("store folder")]
  subgraph docker["Docker, optional: compose.yml"]
    p["container prometheus<br/>:9090"]
    g["container grafana<br/>:3000"] --> p
  end
  p -- "host.docker.internal:7421<br/>needs -metrics-addr" --> s
```

### In a codespace: containers inside a container

The codespace is a container itself (`.devcontainer/Dockerfile`), with its own Docker in it.

```mermaid
flowchart TB
  b["your browser"] -- "https://NAME-7420.app.github.dev<br/>GitHub login" --> gh["GitHub's proxy"]
  subgraph cs["codespace (a container)"]
    s["doppel serve<br/>127.0.0.1:7420, a process"] --> d[("store folder")]
    subgraph dk["Docker inside the codespace"]
      l1["container doppel-laptop-a<br/>own name and files, doppel agent"]
      l2["container doppel-laptop-b<br/>own name and files, doppel agent"]
      k["container doppel-control-plane<br/>kind: a whole Kubernetes node"]
    end
    l1 -- "127.0.0.1:7420" --> s
    l2 -- "127.0.0.1:7420" --> s
  end
  gh --> s
```

- **The laptops share the codespace's network** (`--network host`), so 127.0.0.1 is the server
  for them too. Their files, names and processes are their own.
- **Their image is plain Debian.** `laptop.sh` builds doppel and mounts it into them, so a
  new build needs no new image.
- **The Kubernetes cluster is separate:** it has a server and a store of its own. Both servers
  want port 7420, so run one at a time.

### In Kubernetes: containers in pods

| Pod | Image | Runs | Lives | Data |
| --- | --- | --- | --- | --- |
| `doppel-0` | `doppel` | `doppel serve` | always, 1 replica | own volume at `/data` |
| `doppel-backup-photos-…` | `doppel` | `doppel push` | minutes, every night | the application's volume, read-only |
| `make-photos-…` (demo) | `doppel` | `doppel testdata` | once | writes the demo's volume |
| `prometheus-…`, `grafana-…` (optional) | their own | their own | always | lost with the pod |

Who talks to whom is in [section 21](#21-in-a-kubernetes-cluster). From outside
the cluster, the only way in is `kubectl port-forward`: then 127.0.0.1:7420 is this server.

### The image

```mermaid
flowchart LR
  src["source"] --> b["stage 1: golang<br/>builds one static file"] -- "/doppel" --> f["stage 2: distroless<br/>no shell, user 65532"] --> i["image doppel:dev"]
  i -- "kind load" --> k["cluster"]
```

## Open questions (shown nowhere above yet)

- **APFS clones and reflinks** appear as duplicates but share blocks, so deleting one may free little. (Hardlinks: solved in week 2, [ADR 0003](decisions/0003-exclude-hardlinks.md).)
- **Files changing mid-scan**: solved in week 2 by detection and skip ([ADR 0005](decisions/0005-skip-files-changed-during-scan.md)). A delete feature must re-verify right before deleting.
