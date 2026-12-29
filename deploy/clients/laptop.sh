#!/usr/bin/env bash
# Plays another machine: a container with its own name, its own files, and an
# agent. First choose "Add a client" in the UI, then paste the token here.
#
#   deploy/clients/laptop.sh laptop-a      start it (again)
#   docker rm -f doppel-laptop-a           throw it away
set -euo pipefail
cd "$(dirname "$0")/../.."
name=${1:?usage: laptop.sh NAME [SERVER]}
server=${2:-http://127.0.0.1:7420}
bin=${XDG_CACHE_HOME:-$HOME/.cache}/doppel-laptop

mkdir -p "$bin"
CGO_ENABLED=0 go build -o "$bin/new" ./cmd/doppel
mv "$bin/new" "$bin/doppel" # replaced, not overwritten: another laptop may be running it

tty=; [ -t 0 ] && tty=-t
if docker container inspect "doppel-$name" >/dev/null 2>&1; then
  exec docker start -ai "doppel-$name"
fi
# The host's network, so that 127.0.0.1 is the server. The files are its own.
exec docker run -i $tty --name "doppel-$name" --hostname "$name" --network host \
  -e SERVER="$server" -v "$bin:/usr/local/lib/doppel:ro" debian:bookworm-slim bash -c '
    ln -sf /usr/local/lib/doppel/doppel /usr/local/bin/doppel
    if [ -e ~/.config/doppel-agent/agent.json ]; then exec doppel agent; fi
    [ -e /home/me/Documents ] || doppel testdata -to /home/me/Documents -size 100MiB >/dev/null
    exec doppel agent -join "$SERVER" -allow /home/me'
