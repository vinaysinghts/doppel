#!/usr/bin/env bash
# Tests laptop.sh: two containers back up into one store of a real server.
set -euo pipefail
cd "$(dirname "$0")/../.."
work=$(mktemp -d); url=http://127.0.0.1:7466
trap 'docker rm -f doppel-check-a doppel-check-b >/dev/null 2>&1 || true; kill $(jobs -p) 2>/dev/null || true' EXIT
die() { echo "FAILED: $*" >&2; tail -20 "$work"/*.log >&2; exit 1; }
api() { curl -fsS -H 'X-Doppel: 1' "$@"; }

go build -o "$work/doppel" ./cmd/doppel
"$work/doppel" serve -addr 127.0.0.1:7466 -state "$work/state" > "$work/serve.log" 2>&1 &
for _ in $(seq 30); do api $url/healthz >/dev/null 2>&1 && break; sleep 1; done

online() { api $url/api/state | jq -e --arg n "$1" '.clients[] | select(.name == $n and .online and .host == $n)' >/dev/null; }
backup() {
  id=$(api -d "{\"kind\":\"ingest\",\"client\":\"$1\",\"source\":\"/home/me/Documents\",\"store\":\"$work/store\"}" $url/api/runs | jq -r .id)
  for _ in $(seq 120); do
    run=$(api "$url/api/runs/$id"); s=$(jq -r .status <<<"$run")
    case $s in done) jq -c .result <<<"$run"; return;; queued|running) sleep 1;; *) die "backup of $1: $run";; esac
  done
  die "backup of $1 takes too long"
}
for n in check-a check-b; do
  api -d "{\"name\":\"$n\"}" $url/api/clients | jq -r .token | deploy/clients/laptop.sh $n $url > "$work/$n.log" 2>&1 &
  for _ in $(seq 120); do online $n && break; sleep 1; done
  online $n || die "$n didn't connect"
  api "$url/api/browse?client=$n&path=/home/me" | jq -e '.folders[] | select(.name == "Documents")' >/dev/null || die "browse $n"
  backup $n
done
[ "$(backup check-a | jq .read)" = 0 ] || die "unchanged files were read again"
docker exec doppel-check-a doppel testdata -to /home/me/Documents -change 5 >/dev/null
[ "$(backup check-a | jq .read)" -gt 0 ] || die "changed files were not read"
docker stop -t 5 doppel-check-a >/dev/null
deploy/clients/laptop.sh check-a > "$work/again.log" 2>&1 < /dev/null &
for _ in $(seq 30); do online check-a && break; sleep 1; done
backup check-a >/dev/null # connected again without a token
[ "$(api $url/api/state | jq '[.plans[] | .snapshots | length] | sort == [1, 4]')" = true ] || die "snapshots"
echo "ok: two machines, one store"
