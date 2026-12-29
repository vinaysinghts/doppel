#!/usr/bin/env bash
# End-to-end check in a real cluster: install, back up a volume, kill the server
# in the middle, stop it cleanly, upgrade, and read the metrics. Used by CI.
set -euo pipefail
cd "$(dirname "$0")/../.."
forward=
finish() {
  status=$?
  if [ $status -ne 0 ]; then
    echo "== state at the failure"
    kubectl get pods,jobs,pvc -o wide || true
    kubectl get events --sort-by=.lastTimestamp | tail -25 || true
    kubectl logs doppel-0 --tail 40 || true
    kubectl logs doppel-0 --previous --tail 20 || true
    kubectl logs -l doppel-client=true --tail 30 || true
  fi
  kill "$forward" 2>/dev/null || true
  exit $status
}
trap finish EXIT
ok() { echo "ok: $*"; }
die() { echo "FAILED: $*"; exit 1; }

echo "== chart"
helm lint deploy/helm/doppel -f deploy/kubernetes/demo-values.yaml
deploy/kubernetes/up.sh
ok "installed in a namespace that allows restricted pods only"

token() { kubectl get secret doppel-token -o jsonpath='{.data.token}' | base64 -d; }
T=$(token)
connect() {
  kill "$forward" 2>/dev/null || true
  kubectl port-forward svc/doppel 7420 >/dev/null 2>&1 & forward=$!
  for _ in $(seq 60); do curl -fsS http://127.0.0.1:7420/healthz >/dev/null 2>&1 && return; sleep 0.5; done
  die "no answer from doppel"
}
api() { curl -fsS -H "Authorization: Bearer $T" -H 'X-Doppel: 1' "$@"; }
state() { api http://127.0.0.1:7420/api/state; }
verify() {
  api -d '{"kind":"verify","store":"/data/store"}' http://127.0.0.1:7420/api/runs >/dev/null
  for _ in $(seq 120); do
    s=$(state | jq -r '.runs[0].status')
    case $s in done) return;; failed|interrupted) state | jq '.runs[0]'; die "verify is $s";; esac
    sleep 1
  done
  die "verify takes too long"
}
backup() { kubectl create job "$1" --from=cronjob/doppel-backup-photos >/dev/null; }
finished() { kubectl wait --for=condition=complete "job/$1" --timeout 5m >/dev/null; kubectl logs "job/$1"; }

echo "== token"
connect
[ "$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:7420/api/state)" = 401 ] || die "open without a token"
[ "$(state | jq '.stores | length')" = 1 ] || die "no store"
ok "closed without the token, open with it"

echo "== the server is killed during the first backup"
backup first
for _ in $(seq 600); do # until some data has arrived
  n=$(state | jq '.stores[0].log_bytes // 0'); [ "$n" -gt 20000000 ] && break; sleep 0.1
done
[ "$n" -gt 20000000 ] || die "the backup didn't start"
kubectl delete pod doppel-0 --grace-period=0 --force 2>/dev/null
killed=$(date +%s)
[ "$(kubectl get job first -o jsonpath='{.status.succeeded}')" != 1 ] || die "the backup was over before the kill; make the test data bigger"
out=$(finished first); echo "$out"
took=$(( $(date +%s) - killed )); echo "finished $took s after the kill"
# A pod that is gone doesn't close its connections. If this fails, the client
# waited for a dead one.
[ $took -lt 75 ] || die "the backup needed $took s after the kill"
grep -q '(0 retries)' <<<"$out" && die "the backup never noticed: this checked nothing"
[ "$(kubectl get pods -l app.kubernetes.io/component=backup -o name | wc -l)" = 1 ] || die "the backup needed a second pod"
kubectl wait --for=condition=ready pod/doppel-0 --timeout 2m >/dev/null
connect; verify
ok "the backup went on by itself, and every chunk is intact"

echo "== nothing changed"
backup second; out=$(finished second); echo "$out"
grep -q 'read: 0 files' <<<"$out" || die "unchanged files were read again"
ok "the second backup opened no file"

echo "== clean stop"
start=$(date +%s)
kubectl logs -f doppel-0 > /tmp/doppel-stop.log & logs=$!
kubectl delete pod doppel-0 >/dev/null
wait $logs || true
took=$(( $(date +%s) - start ))
grep -q '^stopped' /tmp/doppel-stop.log || { cat /tmp/doppel-stop.log; die "killed instead of stopped"; }
[ $took -lt 45 ] || die "the stop took $took s"
ok "stopped by itself, new pod after $took s"

echo "== upgrade"
helm upgrade doppel deploy/helm/doppel -f deploy/kubernetes/demo-values.yaml --set practice=true --wait --timeout 3m >/dev/null
[ "$(token)" = "$T" ] || die "the upgrade changed the token"
connect
[ "$(state | jq '.plans[0].snapshots | length')" = 2 ] || die "snapshots are gone"
[ "$(state | jq .practice)" = true ] || die "the new setting is not used"
ok "same token, same snapshots, new setting"

echo "== who may connect"
try() { kubectl run "$1" --image=curlimages/curl:8.15.0 --restart=Never --labels="$2" --overrides='{"spec":{"securityContext":{"runAsNonRoot":true,"runAsUser":100,"seccompProfile":{"type":"RuntimeDefault"}},"containers":[{"name":"'"$1"'","image":"curlimages/curl:8.15.0","args":["-sS","-m","8","http://doppel:7420/healthz"],"securityContext":{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]}}}]}}' >/dev/null
  for _ in $(seq 90); do p=$(kubectl get pod "$1" -o jsonpath='{.status.phase}'); case $p in Succeeded|Failed) echo "$p"; return;; esac; sleep 1; done; echo "$p"; }
[ "$(try friend doppel-client=true)" = Succeeded ] || die "a client can't connect"
[ "$(try stranger app=other)" = Failed ] || die "any pod can connect"
ok "only pods with the client label"

echo "== monitoring"
kubectl apply -k deploy/monitoring >/dev/null
kubectl rollout status deployment/prometheus deployment/grafana --timeout 4m
kubectl port-forward svc/prometheus 9090 >/dev/null 2>&1 & prom=$!
for _ in $(seq 60); do
  up=$(curl -fsS --get http://127.0.0.1:9090/api/v1/query --data-urlencode 'query=doppel_backup_last_success_timestamp_seconds{source="/sources/photos"} > 0' 2>/dev/null | jq '.data.result | length' || true)
  [ "$up" = 1 ] && break; sleep 2
done
kill $prom
[ "$up" = 1 ] || die "Prometheus has no numbers from doppel"
ok "Prometheus sees the backup"
