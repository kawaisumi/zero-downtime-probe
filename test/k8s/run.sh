#!/usr/bin/env bash
# Rolls three services in a real cluster and checks what zdprobe says about them.
# Needs a cluster with the image zdprobe-demo:test loaded, kubectl and zdprobe.
set -euo pipefail
cd "$(dirname "$0")"
kubectl=${KUBECTL:-kubectl}
zdprobe=${ZDPROBE:-zdprobe}
reports=${REPORTS:-$(mktemp -d)}
mkdir -p "$reports"

node=$($kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')
$kubectl apply -f abrupt.yaml -f graceful.yaml -f stubborn.yaml
$kubectl rollout status deploy/abrupt deploy/graceful deploy/stubborn --timeout=120s
sleep 5 # kube-proxy may take a moment to open the new node ports

roll() { # service, port, expected exit code, more flags
  local name=$1 port=$2 want=$3 code=0
  shift 3
  "$zdprobe" run --url "http://$node:$port/" --rps 100 --warmup 3s --cooldown 8s "$@" \
    --report-md "$reports/$name.md" --report-json "$reports/$name.json" -- \
    sh -c "$kubectl rollout restart deploy/$name && $kubectl rollout status deploy/$name --timeout=120s" || code=$?
  if [ "$code" != "$want" ]; then
    echo "$name: zdprobe exited with $code, want $want" >&2
    return 1
  fi
}
roll abrupt 30081 1
roll graceful 30082 0

# The old pods ignore SIGTERM and get killed 20 seconds later. By then kubectl has
# reported success, so a short cooldown misses it, and must say that it may have.
# At 500 requests per second, some are always in progress when a pod gets killed.
busy=(--rps 500 --connection-mode keepalive --connections 20)
roll stubborn 30083 0 "${busy[@]}" --cooldown 1s
grep -q '"cooldown_may_be_short"' "$reports/stubborn.json" || { echo "stubborn: no warning about the cooldown" >&2; exit 1; }
sleep 22 # until those pods are gone
roll stubborn 30083 1 "${busy[@]}" --cooldown 25s
grep -q "ignored SIGTERM" "$reports/stubborn.md" || { echo "stubborn: the report misses the reason" >&2; exit 1; }
echo "Reports are in $reports"
