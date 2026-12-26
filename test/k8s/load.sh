#!/usr/bin/env bash
# Builds zdprobe and the demo service, and loads the service into a kind cluster.
set -euo pipefail
cd "$(dirname "$0")/../.."
dir=$(mktemp -d)
CGO_ENABLED=0 go build -o "$dir/server" ./test/k8s/server
cp test/k8s/server/Dockerfile "$dir/"
docker build -t zdprobe-demo:test "$dir"
kind load docker-image zdprobe-demo:test
go install ./cmd/zdprobe
if [ -n "${GITHUB_PATH:-}" ]; then echo "$(go env GOPATH)/bin" >> "$GITHUB_PATH"; fi
