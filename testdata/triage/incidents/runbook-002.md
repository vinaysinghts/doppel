# Runbook: rotate the server TLS certificate without agent downtime
kind: runbook
tags: security, certificates
---
1. Issue the new certificate from the internal CA with the same subject names.
2. Install it alongside the old one; the server serves both during the overlap.
3. Restart the server service in a maintenance window; agents reconnect automatically.
4. Confirm all agents checked in, then remove the old certificate.
