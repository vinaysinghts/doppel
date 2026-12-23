# 0023: Run logs, test data and a store viewer

**Status:** accepted

## Problem

Three questions had no good answer:

1. A command failed an hour ago and the terminal is closed. What happened?
   Jobs started in the UI were saved, but commands and the server's own errors
   were not.
2. Is the dedupe ratio right? On real folders nobody knows the true answer.
3. What is in the store? There were totals, but no way to see one file's
   chunks, or who shares them.

## Decisions

### Logs: JSON lines, one file per day, kept for 30 days

Every command and the server add to `doppel-YYYY-MM-DD.jsonl` in the user's
config folder. Each line has the run ID, so `doppel logs -run ID` shows one
run even when several wrote at the same time.

- The start of a run is written before the work. A run with a start and no end
  was killed.
- `doppel logs -bundle FILE.zip` packs logs, version and machine facts for a
  bug report. It has folder names in it, so look before you share it.
- `triage logs` takes the last failed run and searches the incidents for it.
- A log that can't be written never fails a backup.
- Not chosen: a log server (Loki, ELK). It is right for many machines, and
  JSON lines are what its agents read, so nothing here has to change for it.

### Test data: our own generator, beside fio and vdbench

| | Known dedupe answer | Many files, small edits | A second day | Raw disk speed |
|---|---|---|---|---|
| `fio` (`dedupe_percentage`) | yes, per block | no | no | yes |
| `vdbench` (`dedupratio`) | yes, per block | files, not inserts | no | yes |
| `doppel testdata` | yes, whole-file and per chunk | yes | `-change` | no |

fio and vdbench repeat aligned blocks. Fixed-size chunking finds all of those,
so they can't show why content-defined chunking is needed. `testdata` inserts
bytes in the middle of files, which shifts everything after them. Use fio to
measure a disk, and `testdata` to check dedupe.

It writes only into an empty folder or one it made itself (a marker file), so
it can't change real files. The same seed gives the same bytes.

### Viewer: read-only API calls, drawn in the UI

`tree`, `layout`, `users` and `segments` only read, so they run beside backups.
`users` reads every snapshot's file list: the store has no table from chunk to
files. Such a table would make every backup slower to speed up a question that
is asked a few times a month.

## Measured

200 MiB of test data: a perfect chunker would store 159.4 MiB, doppel stored
160.4 MiB. After `-change 5` there were 167.8 KiB of new bytes, and the next
backup stored 312.6 KiB, because one new byte costs a whole chunk.

## Known limits

- Logs hold folder names. They stay on the machine, readable by the user only.
- The segment map counts chunks in the index. Chunks of forgotten snapshots are
  in it until space is reclaimed.
- One damaged byte in the *newest* segment makes recovery cut everything after
  it, even when valid records follow. They are saved in a `.dropped` file, but
  not used. Telling a torn tail from damage in the middle is the next step.
