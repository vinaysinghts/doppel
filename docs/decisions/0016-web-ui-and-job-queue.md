# 0016: Web UI as a job queue around the existing commands

**Status:** accepted (`doppel serve`, `internal/jobs`, `cmd/doppel/web`)

## Problem
Everything doppel does was visible only as terminal text. Wanted on one page:
backups grouped by source and store, restore to the same or another place,
store statistics, garbage collection, and each job's full output.

## Decision

### 1. A job is the same command line
The manager runs the existing `ingest`, `restore`, `gc`, `verify` and `forget`
functions in-process, with their output captured. The UI has no second
implementation to drift from the CLI, and shows the equivalent command for
every job. Rejected: starting a child process per job (needs the binary's
path, signals and pipes; differs on Windows).

### 2. Progress is read from the structured logs (ADR 0011)
Jobs run with `-log-format json`; "progress" lines carry raw numbers, and the
final line becomes the job's result. Anything on the page is also in the log.

### 3. One queue per store
*Replaced by [ADR 0020](0020-parallel-jobs.md): backups and restores on one
store now run in parallel.*

A store is locked by one process at a time (ADR 0014). The server therefore
holds no store open: each job opens it, works, and closes it, and jobs for one
store run in order while different stores run side by side. This also keeps GC
away from running backups. Statistics are read without opening the store
(file sizes, snapshot files, the checkpoint's header), so they work during a
job.

### 4. Server-sent events, not polling or WebSockets
Updates only flow server to browser. SSE is plain HTTP and reconnects by
itself. A subscriber that falls 256 events behind is dropped, so a sleeping
tab can't slow a backup; it reconnects and re-fetches.

### 5. This machine only
The page can read and overwrite any file the user can, and has no login:
- listens on loopback only; any other address is refused;
- `Host` must be a loopback name (stops DNS rebinding);
- changes need an `X-Doppel` header, which other sites can't send without a
  CORS preflight that is never granted (stops CSRF);
- a strict Content-Security-Policy, and all text set with `textContent`, since
  file names are untrusted input.

### 6. No framework, no build step
Three files embedded with `go:embed`: `go build` still gives one binary.

### 7. History on disk
Up to 200 jobs as JSON in the user's config folder (`-state`), written by
rename. Jobs that were running when the server died are marked interrupted.
It is history, not backup data, so it isn't fsynced.

### 8. Nothing moves when a job runs (added after first use)
The first version put a panel for each running job at the top of the page, so
starting or finishing one pushed every section down or up, and finishing a
backup re-sorted the rows. Now a job is drawn only in places that already
exist at the same size when idle:
- chunks travel along the backup's own line; its status replaces "backed up
  2 hours ago";
- verify and GC show on the store's own row;
- a bar of fixed height at the bottom shows the current job, or the last
  result;
- the large animation is in Details, where every box is reserved from the
  start and shows a dash until its number is known;
- backups are listed by name, so finishing one never reorders them.

Checked by recording the position and size of every heading, row and button on
each frame during real jobs: none moved. New Activity rows do push older ones
down, in the last section of the page only.

## Found by testing it in a browser
- **Failed jobs showed as "Stopped".** The context was released before asking
  whether it had been canceled, and releasing it also sets `ctx.Err()`.
- The animation showed duplicates while the counter said 0: "no new
  information" had been treated as "all duplicates".
- Garbage showed as "NaN" after a GC with nothing to do.

## Known limits
- No browsing inside a snapshot: restoring part of it needs its path typed.
- No schedules yet, and no way to stop GC halfway.
- Bytes in progress count finished files, so one huge file moves in one jump.
- Restore in place doesn't delete files added since the snapshot.
- Remote access would need a login and TLS first.

## Interview angle
"The UI is a job queue around the CLI: one queue per store, because the store
lock allows one process. Progress comes from the structured logs, so there is
one source of truth. A server on localhost still needs protecting, because any
web page can send requests to it."
