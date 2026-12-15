#!/bin/sh
# Cross-compile release archives named as install.sh expects:
#   dist/cairn_<os>_<arch>.tar.gz  (+ checksums.txt)
# Upload the contents of dist/ to a GitHub release.
set -eu
cd "$(dirname "$0")/.."
# Version: first argument, else the current tag (v1.2.3 -> 1.2.3), else dev.
VERSION=${1:-$(git describe --tags --exact-match 2>/dev/null || echo dev)}
VERSION=${VERSION#v}
rm -rf dist && mkdir -p dist
for target in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64; do
  os=${target%/*}; arch=${target#*/}
  out="dist/cairn_${os}_${arch}"
  mkdir -p "$out"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags="-s -w -X github.com/codingsushi79/cairn/internal/tui.Version=$VERSION" -o "$out/cairn" .
  tar -czf "$out.tar.gz" -C "$out" cairn
  rm -rf "$out"
  echo "built $out.tar.gz"
done
(cd dist && { command -v sha256sum >/dev/null && sha256sum *.tar.gz || shasum -a 256 *.tar.gz; } > checksums.txt)
