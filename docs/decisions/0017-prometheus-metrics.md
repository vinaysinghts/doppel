# 0017: Prometheus metrics, alerts and a dashboard

**Status:** accepted (`internal/metrics`, `cmd/doppel/metrics.go`, `deploy/monitoring`)

## Problem
Logs explain one run and profiles explain one process. Neither answers "is
every folder backed up?", "is it getting slower week by week?" or "tell me
when something is wrong". Those need numbers over time.

## Decision

### 1. Pull from the long-running server, not push from each command
Prometheus fetches `/metrics` every 10 s. `doppel ingest` in a terminal may be
gone before the next fetch. The usual answers are a Pushgateway (one more
service, and it keeps reporting the last push forever, so a dead job looks
healthy) or a file for node_exporter. Instead `doppel serve` reports for the
stores it knows, and facts about backups are read **from the store** at scrape
time. A terminal backup leaves a snapshot, so it counts without reporting
anything.

### 2. Two kinds of number
- **Events are counted when they happen:** jobs, bytes, fsync waits, requests.
  They restart at 0 with the process; `rate()` and `increase()` expect that.
- **State is read when asked:** store size, free disk, newest snapshot. No
  copy is kept, so there is nothing to drift or to lose in a restart.

### 3. Report the time of the last success, not its age
`doppel_backup_last_success_timestamp_seconds` stays true if doppel stops,
and Prometheus subtracts it from now. Alerting on the age of the last good
backup catches failures *and* backups that never started; alerting on failed
jobs catches only the first.

### 4. Missing is not zero
An unplugged store reports `doppel_store_up 0` and nothing else. "0 bytes" or
"never backed up" would be a false reading. The reverse also matters: every
job counter is created at 0 on start, because `increase()` can't see a counter
whose first value is already 1, so the first failure would raise no alert.
Both are tested, the second in `alerts_test.yml`.

### 5. Labels come from small sets
Every label combination is a separate series, kept for as long as Prometheus
keeps data. Labels are job kind, status, store, source and route **pattern**
(`GET /api/runs/{id}`). Never a job ID, a URL or a file path. One job is a
question for the logs, which carry `run_id`.

### 6. Fsync wait is a histogram
Percentiles worked out in the process can't be combined or re-cut later.
Bucket counts can be added across machines and time. The price: a p99 is only
as precise as the bucket it lands in, so buckets are dense from 0.5 ms to
100 ms, where disks differ. The store only takes a callback
(`Options.ObserveFsync`) and knows nothing about Prometheus.

### 7. A separate address, off by default
The UI port answers only to loopback names (ADR 0016), and Prometheus in a
container asks for `host.docker.internal`. Rather than loosen that check,
`-metrics-addr` opens a second port that serves `/metrics` and nothing else.
It shows folder names and sizes to whoever can reach it.

### 8. Own text format, for now
`internal/metrics` is about 270 lines instead of the official
`client_golang`. Honest reasons: the build machine used for this step can't
download modules, and writing it teaches what the library does. The library
is the better choice for a team: exemplars, native histograms, a linter, and
nobody maintains it here. Metric names follow its conventions, so moving is a
change to two files and no dashboard.

## Checked with the real tools
`deploy/monitoring/check.sh` runs in CI: `promtool` lints the metrics and
unit-tests the alerts; Prometheus scrapes a doppel that runs real jobs; every
dashboard query must return data; and a browser opens the dashboard and fails
on any panel that is missing, empty or in error.

## Known limits
- Commands run in a terminal don't add to the event counters or fsync
  histogram; only their snapshots are seen.
- Each scrape reads the snapshot files of every known store. Cheap at tens of
  snapshots; at thousands it needs a cache. A hung network disk hangs the
  scrape, which then shows as doppel being down.
- Garbage is known only when a GC or dry run has measured it.
- "Last verified" comes from the job history (200 jobs), so it can be
  forgotten, which errs towards an alert.
- A folder backed up once on purpose will alert after 7 days. Remove its
  store from the UI, or forget its snapshots.
- No Alertmanager: alerts are visible in Prometheus, not sent.

## Interview angle
"The most useful backup metric is the timestamp of the last success, because
it also catches the job that never ran. And I test alerts: a counter that is
born at 1 never triggers increase(), so I create every series at 0."
