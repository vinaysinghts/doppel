# 0029: Clients: back up other machines from the UI

**Status:** accepted (`internal/clients`, `cmd/doppel/agent.go`, `internal/api/agent.go`)

## Problem

The UI could only browse and back up the machine that runs `doppel serve`. Another
machine had to run `doppel push` itself. And snapshots recorded a path but not a
machine: `/home/me/Documents` of two laptops looked like one folder.

## Decisions

### A client is a thing of its own, and folders belong to it
The UI groups backups by machine. A backup is identified by **client + folder +
store**, everywhere: "which snapshot is the previous one", `forget -keep-last`,
health, reminders and metrics. An empty client is the server itself, so old
snapshots and settings stay valid.

### The agent calls the server, never the other way round
`doppel agent` asks "anything for me?". The server holds the question open for up to
25 s and answers at once when there is work (long polling).

| | Server connects to the client | **Agent asks the server** |
|---|---|---|
| Open port on every laptop | yes | no |
| Behind a router, or a changing address | breaks | works |
| Who is there? | must be probed | whoever asked lately |

A WebSocket would do too, but it needs its own handling of reconnects, proxies and
tokens. Plain requests already have all that.

### The token is the name
Each client gets its own token. The server derives the name from the token and never
believes a name in a request, so laptop B can't fetch the jobs of laptop A. Removing
a client makes one token useless and leaves the others alone.

- Shown once. The server keeps only its SHA-256, so its files don't contain a way in.
  A fast hash is enough: the token is 256 random bits, not a password to guess.
- Pasted when the agent asks, not a flag: flags stay in the shell's history.
- It opens 8 routes, listed in `clientRoutes`. Everything else is refused, also what
  gets added to the API later. A client sees only its own snapshots.

### Neither side trusts the other more than needed
The agent takes two kinds of task, *list this folder* and *back this folder up*,
not a command line. It checks `-allow` itself, after following symlinks. So a
taken-over server can read the allowed folders, but not `~/.ssh` if only
`~/Documents` is allowed, and it can't run anything.

### The agent says what it is doing; the server compares
Handing out a task once and forgetting about it loses the task when the answer gets
lost. Instead every question lists the tasks the agent is **running**:

| Task | Meaning | Server does |
|---|---|---|
| in the list | being worked on | nothing |
| not in it, no report yet | the answer got lost | sends it again |
| not in it, but had reports | the agent was restarted | fails the job, saying so |

Reports are numbered, so one that is sent twice counts once.

### A remote backup is an ordinary job
The job runs `remote-backup`, which passes the work to the agent and the agent's
output back. The agent runs the existing `push`. So queueing, progress, the stop
button, history and logs needed no second version.

## Known limits
- **Restoring to a client isn't possible yet.** Restore to a folder of the server.
- **No TLS.** On an untrusted network, use a tunnel (SSH, WireGuard).
- **A side channel of dedupe:** a client may ask "is this chunk in the store?", and so
  learn that *someone* has a file it already has itself. Clients that mustn't know
  this about each other need separate stores.
- Any client may write to any of the server's stores.
- One machine per token. Two agents with one token would each make the other's jobs
  look lost. On one machine a lock file prevents it.
- The agent runs as long as its terminal, unless you make it a service.

## In an interview
> "Agents poll, so clients need no open port. Identity comes from the token, never from
> the request. And delivery is level-triggered: the agent reports what it's running and
> the server reconciles, so a lost message or a restart fixes itself."
