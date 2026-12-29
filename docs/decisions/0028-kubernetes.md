# 0028: Running on Kubernetes

**Status:** accepted (`Dockerfile`, `deploy/helm/doppel`, `deploy/kubernetes`)

## Problem

doppel ran on one laptop, for the person sitting at it. In a cluster, other
machines connect, pods are stopped and moved at any time, and nobody watches.

## Decisions

### A StatefulSet with one replica
A store has one writer. A Deployment starts the new pod before the old one has
ended, so two would want one store. A StatefulSet waits, and gives the new pod the
same volume. "Three replicas" would mean three separate stores. Real high
availability needs replication of the log, which is another project.

The lock file is the second line of defence: `ReadWriteOnce` still lets two
pods *on one node* mount the volume. `ReadWriteOncePod` forbids it where the
storage supports it.

### SIGTERM, not only Ctrl-C
Kubernetes asks a pod to stop with SIGTERM. doppel listened only for SIGINT, so
all of its careful shutdown would never have run there. Now: not ready → jobs end →
requests finish (20 s) → stores close with a checkpoint. A clean stop isn't needed
for safety, a kill is safe too. It makes the next start faster.

### Three probes, three questions
| Probe | Asks | If it fails |
|---|---|---|
| startup | is the store open yet? | wait, up to 5 min |
| liveness | does the process answer? | restart |
| readiness | should it get requests? | no traffic, no restart |

Liveness doesn't look at the disk. A restart doesn't cure a full disk; it only
adds an outage on top.

### One token
Listening for other machines needs `-token-file`; without it the server refuses
to start. Programs send a bearer token, a browser asks for it as a password. A
file, because flags are visible to others, and because Kubernetes can replace a
mounted secret without a restart (doppel reads it again).

### Backups push, the server doesn't pull
Each volume gets a CronJob that mounts it read-only and runs `doppel push`. The
server never needs access to application data, and thanks to
[ADR 0027](0027-push-skips-unchanged.md) an unchanged volume takes a second.

### Tell Go about its limits
Go 1.24 counts the CPUs of the node, not of the container. With 64 threads and a
limit of 2 CPUs, Linux stops the whole process for most of each 100 ms period.
The chart sets `GOMAXPROCS` from the limit, and doppel's worker count now
follows it. `GOMEMLIMIT` sits 10% below the memory limit.

### Least privilege
No root, no shell in the image, read-only root file system, no capabilities, no
Kubernetes token, no outgoing connections. The namespace enforces the
`restricted` standard, so the cluster itself checks the chart.

## What the real cluster found

A backup went on by itself after its server was killed, but took 2 min 21 s. A
deleted pod doesn't close its connections, it is just silent. Go's keep-alive gives
up after 9 probes 15 s apart. Now: 3 probes 2 s apart, and at most 60 s for a request
that should be answered at once. The same backup now
takes 12 s, the kill included.

No unit test would have shown this: a killed *process* closes its connections, a
vanished *machine* doesn't.

## Known limits
- **No TLS.** The token crosses the cluster network in clear text. Use an ingress
  or a service mesh with TLS, or don't leave the cluster.
- One token for everything: no users, no read-only access.
- A running application may change files during a backup. For a consistent state,
  take a volume snapshot first and back that up.
- The store has one copy, on one volume. If that is lost, so are the backups.
