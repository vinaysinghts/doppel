#!/usr/bin/env bash
# Makes a small Kubernetes cluster inside Docker (kind), and installs doppel
# with a volume of test data to back up. Run it again after a change to update.
# Needs docker, kind, kubectl and helm. To remove it all:
#   kind delete cluster --name doppel
set -euo pipefail
cd "$(dirname "$0")/../.."

if ! command -v kind >/dev/null && command -v go >/dev/null; then
  echo "kind is missing: installing it with go"
  go install sigs.k8s.io/kind@v0.30.0
  PATH="$PATH:$(go env GOPATH)/bin"
fi
missing=
for tool in docker kind kubectl helm; do
  command -v $tool >/dev/null || missing="$missing $tool"
done
if [ -n "$missing" ]; then
  echo "Please install first:$missing" >&2
  echo "In Codespaces: git pull, then Ctrl+Shift+P, \"Codespaces: Rebuild Container\"." >&2
  exit 1
fi
for i in $(seq 60); do # in a new codespace, Docker needs a moment to start
  docker info >/dev/null 2>&1 && break
  [ "$i" -lt 60 ] || { echo "Docker is installed but not running:" >&2; docker info >&2; exit 1; }
  sleep 1
done

kind get clusters 2>/dev/null | grep -qx doppel || kind create cluster --name doppel --wait 120s
kubectl config use-context kind-doppel >/dev/null
docker build -t doppel:dev .
kind load docker-image doppel:dev --name doppel

kubectl create namespace doppel --dry-run=client -o yaml | kubectl apply -f -
# The strictest standard: no root, no extra rights. The cluster refuses pods
# that ask for more, so this checks our chart too.
kubectl label namespace doppel pod-security.kubernetes.io/enforce=restricted --overwrite
kubectl config set-context --current --namespace doppel >/dev/null

kubectl apply -f deploy/kubernetes/demo.yaml
helm upgrade --install doppel deploy/helm/doppel -f deploy/kubernetes/demo-values.yaml --wait --timeout 3m
kubectl wait --for=condition=complete job/make-photos --timeout 3m
