#!/usr/bin/env bash
# Builds the release files into dist/. Usage: build-release.sh VERSION
set -euo pipefail
version=${1:?usage: build-release.sh VERSION}
cd "$(dirname "$0")"
mkdir -p dist
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do
  os=${target%/*} arch=${target#*/} ext=
  if [ "$os" = windows ]; then ext=.exe; fi
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
    -ldflags "-s -w -X github.com/kawaisumi/zero-downtime-probe/internal/cli.version=$version" \
    -o "dist/zdprobe_${os}_${arch}${ext}" ./cmd/zdprobe
done
cd dist
sha256sum zdprobe_* > checksums.txt
