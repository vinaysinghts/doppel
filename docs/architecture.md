# doppel architecture

Updated every week with the code. Each section says what is **built** and what is
**planned**, so the diagrams never describe code that doesn't exist.

| Week | What changed in the architecture |
| --- | --- |
| 2 | Walk skips extra paths to the same (device, inode): hardlinks excluded before hashing |
| 1 | `dupfind`: single-threaded walk → size filter → SHA-256 → group |

---

## 1. Where the platform is heading

Built parts are solid; planned parts are dashed and grey.

```mermaid
flowchart LR
    cli["dupfind CLI<br/>(week 1)"]
    chunk["Chunking engine<br/>FastCDC (week 2)"]
    store["Storage engine<br/>log-structured chunks + B+tree index<br/>(weeks 3-4)"]
    api["S3-style REST API<br/>(weeks 5-6)"]
    kafka["Kafka<br/>async GC"]
    redis["Redis<br/>metadata cache"]
    k8s["Kubernetes operator<br/>(weeks 7-8)"]
    rag["RAG + tool calling<br/>(weeks 9-10)"]

    cli --> chunk --> store
    api --> store
    api --> redis
    store --> kafka --> store
    k8s -. runs .-> api
    rag --> api

    classDef built fill:#E1F5EE,stroke:#0F6E56,color:#085041
    classDef planned fill:#EFEFEF,stroke:#878787,color:#444444,stroke-dasharray:4 3
    class cli built
    class chunk,store,api,kafka,redis,k8s,rag planned
```

---

## 2. Week 1: packages and who imports whom

Imports point one way only. `dupes` never imports `hashing`: `main` passes the
hash function in, so tests can swap it for a fake.

```mermaid
flowchart TD
    main["cmd/dupfind<br/>package main"]
    scan["internal/scan"]
    dupes["internal/dupes"]
    hashing["internal/hashing"]

    main --> scan
    main --> dupes
    main --> hashing
    dupes --> scan
    hashing -. "passed in as HashFunc<br/>(not imported)" .-> dupes
```

---

## 3. Week 1: data flow and the type at each stage

The types are the contract between stages. Each stage shrinks the data before the
expensive step (reading file contents).

```mermaid
flowchart TD
    root["Root folder (string)"]
    walk["scan.Walk<br/>WalkDir, regular files only, size >= min<br/>skip extra hardlinks (week 2)"]
    files["[]scan.File<br/>Path + Size"]
    bysize["dupes.BySize<br/>drop sizes held by one file"]
    cands["map[int64][]scan.File<br/>size → candidates"]
    hash["HashFunc = hashing.File<br/>SHA-256, 1 MiB buffer per file"]
    byhash["map[string][]string<br/>hash → paths, per size"]
    groups["[]dupes.Group<br/>sorted by wasted bytes"]
    out["Text or JSON + Stats"]

    root --> walk --> files --> bysize --> cands --> hash --> byhash --> groups --> out
```

**Real run (Downloads folder, 14 Dec 2026):** 10,575 files → 8,262 candidates (78%)
→ 122.4 GiB hashed in ~78 s (~1.6 GB/s, likely one CPU core saturated) → 1,943
groups. The walk took 0.24 s; hashing is the whole cost.

---

## 4. Week 1: one run, call by call

```mermaid
sequenceDiagram
    participant M as main / run()
    participant S as scan.Walk
    participant FS as filesystem
    participant D as dupes.Find
    participant H as hashing.File

    M->>S: Walk(root, MinSize)
    loop every directory entry
        S->>FS: WalkDir callback
        FS-->>S: DirEntry (or error)
        Note over S: error on root: return it<br/>error elsewhere: record, continue
    end
    S-->>M: Result{Files, Errors}
    M->>D: Find(files, hashing.File)
    D->>D: BySize: drop unique sizes
    loop every candidate, one at a time
        D->>H: hash(path)
        H->>FS: open + read in 1 MiB chunks
        H-->>D: sha256, bytes read, error?
    end
    D->>D: group by hash, sort groups and paths
    D-->>M: Result{Groups, Stats, Errors}
    M->>M: print text or JSON
```

---

## 5. Week 1: which errors stop the run

```mermaid
flowchart TD
    e["Error happens"]
    where{"Where?"}
    fatal["Return error, exit 1<br/>(root missing or unreadable)"]
    record["Append to Errors, keep going<br/>(permission denied, file vanished,<br/>read failed mid-hash)"]
    report["Shown as 'N skipped'<br/>listed with -v"]

    e --> where
    where -- "root folder" --> fatal
    where -- "any other file or folder" --> record --> report
```

---

## 6. Week 1: memory and I/O (the known problem)

Only one 1 MiB buffer is in use at any moment, so peak memory stays small. But a
**new** buffer is allocated for every file, so total allocation grows with file
count: the benchmark allocated 1.08 GB to hash 64 MB. That is garbage-collector
work, not memory held.

```mermaid
flowchart LR
    subgraph now["Week 1 (built)"]
        f1["file 1"] --> b1["new 1 MiB buffer"] --> g1["garbage"]
        f2["file 2"] --> b2["new 1 MiB buffer"] --> g2["garbage"]
        f3["file N"] --> b3["new 1 MiB buffer"] --> g3["garbage"]
    end
    subgraph next["Week 2 (planned)"]
        p["sync.Pool or one buffer per worker"]
        w1["file 1"] --> p
        w2["file 2"] --> p
        w3["file N"] --> p
    end
```

Single core hashing at ~1.6 GB/s is below what an NVMe SSD can read (3-7 GB/s),
so Week 2 adds a worker pool and measures where the disk becomes the limit.

---

## Open questions (shown nowhere above yet)

- **APFS clones and reflinks** appear as duplicates but share blocks, so deleting one may free little. (Hardlinks: solved in week 2, [ADR 0003](decisions/0003-exclude-hardlinks.md).)
- **Files changing mid-scan**: size at walk time can differ from size at hash time.
