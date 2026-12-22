#!/usr/bin/env bash
# End-to-end check of the monitoring setup with the real Prometheus and
# Grafana: real jobs run, get scraped, and every dashboard query must return
# data. Needs Docker, Go, curl and jq. Used by CI; works on a laptop too.
set -euo pipefail
cd "$(dirname "$0")"
work=$(mktemp -d)
export COMPOSE_PROJECT_NAME=doppel-monitoring-check
cleanup() {
  status=$?
  if [ $status -ne 0 ]; then docker compose logs --tail 40 || true; fi
  docker compose down -v >/dev/null 2>&1 || true
  kill "$server" 2>/dev/null || true
  rm -rf "$work"
  exit $status
}
server=
trap cleanup EXIT

wait_for() { # description, command...
  local what=$1; shift
  for _ in $(seq 60); do if "$@" >/dev/null 2>&1; then echo "ok: $what"; return; fi; sleep 2; done
  echo "FAILED: $what"; return 1
}

echo "== rules"
docker compose run --rm -T --entrypoint promtool prometheus check config /etc/prometheus/prometheus.yml
docker compose run --rm -T --entrypoint promtool prometheus test rules /etc/prometheus/alerts_test.yml

echo "== doppel"
(cd ../.. && go build -o "$work/doppel" ./cmd/doppel)
"$work/doppel" serve -addr 127.0.0.1:7420 -metrics-addr 0.0.0.0:7421 -state "$work/state" & server=$!
wait_for "doppel serves metrics" curl -fsS http://127.0.0.1:7421/metrics
curl -fsS http://127.0.0.1:7421/metrics > "$work/metrics.txt"
docker compose run --rm -T --entrypoint promtool prometheus check metrics < "$work/metrics.txt"

docker compose up -d
prom() { curl -fsS --get http://127.0.0.1:9090/api/v1/query --data-urlencode "query=$1"; }
has_data() { prom "$1" | jq -e '.status == "success" and (.data.result | length) > 0'; }
wait_for "Prometheus scrapes doppel" has_data 'up{job="doppel"} == 1'

echo "== real jobs"
mkdir "$work/src"
for i in 1 2 3 4; do head -c 8000000 /dev/urandom > "$work/src/$i"; cp "$work/src/$i" "$work/src/$i.copy"; done
job() {
  curl -fsS -H 'X-Doppel: 1' -d "$1" http://127.0.0.1:7420/api/runs >/dev/null
  wait_for "$1" has_data "sum(doppel_jobs_total{kind=\"$(jq -r .kind <<<"$1")\",status=\"done\"}) >= $2"
}
store="$work/store"
job "{\"kind\":\"ingest\",\"source\":\"$work/src\",\"store\":\"$store\"}" 1
head -c 30000000 /dev/urandom > "$work/src/new"
job "{\"kind\":\"ingest\",\"source\":\"$work/src\",\"store\":\"$store\"}" 2
job "{\"kind\":\"verify\",\"store\":\"$store\"}" 1
job "{\"kind\":\"gc\",\"store\":\"$store\"}" 1

echo "== dashboard"
wait_for "Grafana has the dashboard" curl -fsS http://127.0.0.1:3000/api/dashboards/uid/doppel
wait_for "Grafana reaches Prometheus" curl -fsS "http://127.0.0.1:3000/api/datasources/proxy/uid/prometheus/api/v1/query?query=up"
bad=0
while IFS= read -r expr; do
  if ! has_data "${expr//\$__rate_interval/5m}" >/dev/null; then echo "no data: $expr"; bad=1; fi
done < <(jq -r '.panels[].targets[].expr' grafana/dashboards/doppel.json)
[ $bad -eq 0 ] && echo "ok: every dashboard query returns data"
if [ -n "${SCREENSHOT:-}" ]; then
  google-chrome --headless --no-sandbox --hide-scrollbars --window-size=1500,1650 --timeout=15000 \
    --screenshot="$SCREENSHOT" "http://127.0.0.1:3000/d/doppel/doppel?from=now-5m&to=now&kiosk" || true
fi
exit $bad
