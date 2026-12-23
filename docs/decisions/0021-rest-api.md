# 0021: An HTTP API built on content addresses

**Status:** accepted (`internal/api`, `cmd/doppel/push.go`)

## Problem
Backing up needed the files and the store on one machine. A client elsewhere
should be able to back up without sending data the store already has.

## Decision

### 1. The client dedupes, the server checks
1. `POST .../chunks/missing`: which of these fingerprints do you lack?
2. `POST .../chunks` or `PUT .../chunks/{sha256}`: send only those.
3. `POST .../snapshots`: the file list. This is the commit point.

Container registries work the same way (blobs first, then a manifest). The
server hashes every chunk itself and never believes a client's name for it: a
wrong one would corrupt every file that shares the chunk.

### 2. Idempotent by construction
A chunk's URL is the hash of its content, so `PUT` twice is the same as once: 201
the first time, 204 after. A client that lost an answer just sends again. No
idempotency keys, no upload sessions.

### 3. The commit checks every reference
Uploaded chunks belong to no snapshot yet, so a GC may delete them before the
file list arrives. Instead of reserving them in a session that would need
timeouts, the commit looks up every chunk and answers **409 with the missing
ones**. The client sends those and tries again. GC can't run during the
commit, and afterwards the chunks are in use.

### 4. Bulk upload besides PUT
One request per chunk means one fsync wait per chunk. The bulk request stores
up to 16 MiB with one. 2,000 chunks of 19 KB over 8 connections: 0.64 s with
`PUT`, 0.15 s in bulk. `push` uses bulk.

### 5. Say no early
Every body has a size limit. At most 32 uploads are held in memory; after 2 s
of waiting, a client gets 503 with `Retry-After`. `push` waits twice as long
after each refusal, plus a random part, so clients that were refused together
don't return together.

### 6. Streams, not big documents
The file list is newline-delimited JSON, read one file at a time: a million
files don't have to fit in memory. Downloads read one chunk at a time and
support `Range`. Listings page by "after this path", which stays correct
without counting.

### 7. The description is tested
`openapi.json` is written by hand. One test compares its operations with the
registered routes; in all other API tests, a status it doesn't mention is a
failure. CI also runs an OpenAPI linter.

### 8. Behind the same guard
Loopback names only, and changes need the `X-Doppel` header (ADR 0016).
Downloads are always `attachment`: a backup can contain a web page, which must
not run as part of doppel's own site.

## Measured (cloud VM, 2 cores, client and server on the same machine)
2.8 GiB in 1,500 new files: 24 s with `push`, about 8 s with a local backup.
Second push: 5.4 s, 0 bytes of file data sent.

## Known limits
- No login and no TLS, so the server still listens on this machine only. That
  has to come before real remote clients.
- ~~`push` reads every file every time~~: fixed in [ADR 0027](0027-push-skips-unchanged.md).
- `push` builds the whole file list in memory before sending it.
- Finding one file reads the snapshot's list from the start.
- Repeating step 3 after a lost answer makes a second, identical snapshot.
- After an API request the store stays open for 20 s, so a command in a
  terminal is told it is in use.

## Interview angle
"Chunks are named by their hash, so uploads are idempotent without keys or
sessions. The hard part was GC running between upload and commit. I didn't
lock or reserve anything: the commit checks every chunk and returns 409 with
what is missing."
