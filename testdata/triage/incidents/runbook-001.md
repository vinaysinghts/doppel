# Runbook: safely truncate a torn chunk log tail
kind: runbook
tags: integrity, crash, recovery
---
Use when startup reports a checksum mismatch on the last record of the active segment.
1. Stop ingest. Copy the segment file aside before changing anything.
2. Run the recovery scan; it reports the offset of the last valid record.
3. Truncate the segment at that offset and fsync the file and its directory.
4. Restart and re-run any backup whose last chunks were in the truncated tail.
Never truncate a sealed segment: damage there is not a crash tail and needs investigation.
