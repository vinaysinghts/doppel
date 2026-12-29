#!/usr/bin/env bash
# Makes a small Kubernetes cluster inside Docker (kind), and installs doppel
# with a volume of test data to back up. Run it again after a change to update.
# Needs docker, kind, kubectl and helm. To remove it all:
#   kind delete cluster --name doppel
set -euo pipefail
cd "$(dirname "$0")/../.."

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
