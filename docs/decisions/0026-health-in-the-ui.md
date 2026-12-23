# 0026: Health checks and trends in the UI

**Status:** accepted

## Problem

The question "are my backups all right?" had an answer only in Prometheus and
Grafana. Someone with one laptop shouldn't need Docker to learn that a folder
wasn't backed up for 8 days. And breaking a practice store on purpose looked
like a real problem to the alerts.

## Decisions

### The same questions, asked in two ways
| | Alert (Prometheus) | Health check (UI) |
|---|---|---|
| Looks at | history, sampled every 10 s | the state right now |
| Finds | what went wrong lately | what is still wrong |
| Example | a job failed in the last hour | the *last* backup of this folder failed |

A good backup after a failed one clears the check. A failed verify stays until
one passes, however long that takes: an alert on a counter forgets after a day.

Both use the same limits (7 days, 30 days, 10 GiB, 0.5 s). A test reads
`alerts.yml` and fails if they differ.

Two alerts have no check here: doppel being down, which the page shows by
itself, and chunks stored twice, which is a bug in doppel and nothing a user
could act on.

### A reminder can be turned off per folder
Some folders are backed up once, on purpose. A warning that is always there
teaches people to ignore warnings. When it is off, the metric for the age is
not reported either, so Prometheus stays quiet too.

### Trends in a small file, not a database
One point per store and hour, kept for a year, in `trend.jsonl` beside the job
history. That is under 9,000 lines per store and year. Not chosen: starting
Prometheus from doppel, or SQLite. Two line charts don't justify a second
process or a dependency. Speed, percentiles and many machines stay in Grafana.

### Practice is a label
Jobs, damage and store metrics carry `practice="true"` or `"false"`, and every
alert asks for `"false"`. Leaving practice stores out of `/metrics` would be
simpler, but then practising with Grafana itself would be impossible. An fsync
isn't measured while a fault is set on its store.

## Known limits
- Health is checked when the page asks for it. If nobody looks, nobody knows:
  sending a message needs Alertmanager, or a later step here.
- Existing Grafana data has no practice label, so panels that ask for it start
  empty after the update.
