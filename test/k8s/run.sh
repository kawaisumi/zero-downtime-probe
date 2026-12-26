#!/usr/bin/env bash
# Rolls two services in a real cluster and checks that zdprobe tells them apart.
# Needs a cluster with the image zdprobe-demo:test loaded, kubectl and zdprobe.
set -euo pipefail
cd "$(dirname "$0")"
kubectl=${KUBECTL:-kubectl}
zdprobe=${ZDPROBE:-zdprobe}
reports=${REPORTS:-$(mktemp -d)}

node=$($kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')
$kubectl apply -f abrupt.yaml -f graceful.yaml
$kubectl rollout status deploy/abrupt deploy/graceful --timeout=120s
sleep 5 # kube-proxy may take a moment to open the new node ports

roll() { # service, port, expected exit code
  local code=0
  "$zdprobe" run --url "http://$node:$2/" --rps 100 --warmup 3s --cooldown 8s \
    --report-md "$reports/$1.md" --report-json "$reports/$1.json" -- \
    sh -c "$kubectl rollout restart deploy/$1 && $kubectl rollout status deploy/$1 --timeout=120s" || code=$?
  if [ "$code" != "$3" ]; then
    echo "$1: zdprobe exited with $code, want $3" >&2
    return 1
  fi
}
roll abrupt 30081 1
roll graceful 30082 0
echo "Reports are in $reports"
