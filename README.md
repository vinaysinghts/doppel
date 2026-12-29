# doppel

A backup tool that stores every piece of data only once. It is written in Go, from
the storage format up to the web UI, and runs on a laptop or in Kubernetes.

The project is a way to learn how storage systems work: build one, measure it, and
break it on purpose. Every design decision is written down with its reasons and
measurements in [docs/decisions](docs/decisions).

![The doppel web UI during two backups](docs/ui.png)

## What it does

- **Deduplicates.** Files are cut into chunks where their content says so (FastCDC), so
  one inserted byte changes one chunk, not all that follow. Equal chunks are stored once.
- **Survives crashes.** Chunks go to an append-only log with checksums and group commit.
  After a crash or a damaged byte it keeps every record that can still be read.
- **Backs up only what changed**, and restores files checked chunk by chunk.
- **Cleans up while backups run**, with a concurrent garbage collector.
- **Shows what it does:** a web UI, Prometheus metrics, tested alerts and a Grafana dashboard.
- **Backs up over HTTP.** `doppel push` sends only the chunks the server lacks
  ([OpenAPI](internal/api/openapi.json)).
- **Runs in Kubernetes:** a Helm chart with scheduled backups of volumes.

## Measured

| What | Result |
|---|---|
| Verify a 134.5 GB store, 7 million chunks (18-CPU Mac) | 14.2 s, was 97.3 s before it ran in parallel |
| Push 120,000 unchanged files (2 CPUs) | 1.1 s and 4 requests, was 15.6 s and 120,002 |
| One damaged byte in the log | costs 1 record. In the newest segment, the next backup repairs it |
| Server's pod killed during a backup (CI, every change) | the backup finishes by itself, all chunks intact |

## Try it

You need Go 1.24 or newer. This starts the UI at http://127.0.0.1:7420, for all your
stores at once:

```bash
go run ./cmd/doppel serve
```

With `-practice` it also makes test data and leads you through damaging a store and
repairing it. Those tools refuse to touch real backups:

```bash
go run ./cmd/doppel serve -practice
```

In a small Kubernetes cluster (needs docker, kind, kubectl and helm):

```bash
deploy/kubernetes/up.sh
```

![One file, chunk by chunk, and the files that share a chunk](docs/look-inside.png)

## How it works

```mermaid
flowchart LR
  files[files] --> cut["cut into chunks<br/>FastCDC, about 16 KiB"] --> hash[SHA-256]
  hash --> known{"in the index?"}
  known -- yes --> ref[only refer to it]
  known -- no --> log[("append to the log,<br/>fsync")]
  ref --> man["snapshot: each file's<br/>list of chunks"]
  log --> man
```

A restore goes the other way: snapshot → chunk hashes → index (in memory) → one read at
that position in the log.

| To understand | Read |
|---|---|
| How the parts fit together, with diagrams | [docs/architecture.md](docs/architecture.md) |
| Which file does what, step by step | [docs/code-map.md](docs/code-map.md) |
| The patterns used, and why | [docs/patterns.md](docs/patterns.md) |
| Why it is built this way | [docs/decisions](docs/decisions) |
| How it began, with the first measurements | [docs/weeks-1-2.md](docs/weeks-1-2.md) |

## Commands

Copy only the command lines: zsh, the default shell on a Mac, doesn't accept pasted `#`
comments.

**Back up and restore**

```bash
go run ./cmd/doppel ingest -store ~/doppel-store ~/Documents
go run ./cmd/doppel snapshots -store ~/doppel-store
go run ./cmd/doppel restore -store ~/doppel-store -to ~/restored
go run ./cmd/doppel verify -store ~/doppel-store
go run ./cmd/doppel forget -store ~/doppel-store -keep-last 3
go run ./cmd/doppel gc -store ~/doppel-store -dry-run
```

**Through the server**, while `serve` runs, into a store that its page lists. `-full` reads
unchanged files too:

```bash
go run ./cmd/doppel push -store ~/doppel-store ~/Documents
go run ./cmd/doppel push -full -store ~/doppel-store ~/Documents
curl -s http://127.0.0.1:7420/v1/stores
```

**Other machines.** In the UI, "Add a client" shows a command and a token. Run the command on
the other machine and paste the token. Then you can browse and back up its folders from the UI.
For any machine but the server's own, the server needs a token file and an open address:

```bash
openssl rand -hex 32 > ~/doppel-token
go run ./cmd/doppel serve -addr 0.0.0.0:7420 -token-file ~/doppel-token
```

On the client, the first line connects it, and the second is enough from then on:

```bash
go run ./cmd/doppel agent -join http://SERVER:7420 -allow ~/Documents
go run ./cmd/doppel agent
```

**In a codespace** (or anywhere with Docker), containers can play the other machines. Each has
its own name and files. Add a client called `laptop-a` in the UI, then:

```bash
deploy/clients/laptop.sh laptop-a
```

**Practice in the terminal.** `testdata` knows how much a perfect dedupe would store, and
`damage` breaks one byte. It works only on stores that hold nothing but test data:

```bash
go run ./cmd/doppel testdata -to /tmp/work -size 200MiB
go run ./cmd/doppel ingest -store /tmp/store /tmp/work
go run ./cmd/doppel testdata -to /tmp/work -change 5
go run ./cmd/doppel damage -store /tmp/store
go run ./cmd/doppel verify -store /tmp/store
```

**When something failed.** The second line shows the last failed run, the third packs a
zip for a bug report, the fourth looks for similar incidents:

```bash
go run ./cmd/doppel logs
go run ./cmd/doppel logs -run last-failed
go run ./cmd/doppel logs -bundle report.zip
go run ./cmd/triage logs
```

**Monitoring.** Grafana opens at http://127.0.0.1:3000 (needs Docker). Run the second line in
another terminal:

```bash
go run ./cmd/doppel serve -metrics-addr 127.0.0.1:7421
docker compose -f deploy/monitoring/compose.yml up -d
```

**Measuring tools.** `dupfind` lists identical files, and zips whose content also lies outside
them. `chunkstat` shows what dedupe would save, `segbench` how fast the disk makes writes
durable. The first two never change a file:

```bash
go run ./cmd/dupfind ~/Downloads
go run ./cmd/dupfind -zips ~/Downloads
go run ./cmd/chunkstat ~/Downloads
go run ./cmd/segbench -dir ~/doppel-bench
```

## Tests

```bash
go test -race ./...
go test -run x -bench . -benchmem ./internal/...
```

CI also runs the real Prometheus and Grafana against a live server, and installs the Helm
chart in a real cluster, where it kills the server in the middle of a backup.

## Not there yet

- **Restoring to another machine.** A client can be browsed and backed up from the UI, but its
  files are restored to a folder of the server.
- **No TLS.** With a token, other machines can connect, but only a trusted network keeps
  it secret.
- **One copy.** If the disk with the store is lost, so are its backups. Keep a second copy.
- **Not encrypted** at rest.
- **Old damage isn't repaired by itself.** `verify` finds it in any segment, but only the
  newest one heals at the next backup.
- **The index lives in memory**, about 71 bytes per chunk: 475 MiB for 7 million chunks.
- **AI triage is in progress.** Today `cmd/triage` finds similar incidents by keywords, and
  measures how often it is right. Embeddings and an LLM come next.
