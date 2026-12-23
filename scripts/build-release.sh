#!/usr/bin/env bash
# Builds the release binaries into dist/: one archive per platform and a file
# with their checksums.
#
#   bash scripts/build-release.sh v1.2.0
set -euo pipefail

version="${1:?usage: build-release.sh <version>}"
targets="linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64"

root="$(cd "$(dirname "$0")/.." && pwd)"
dist="$root/dist"
rm -rf "$dist"
mkdir -p "$dist"
cd "$root"

for target in $targets; do
  os="${target%/*}"
  arch="${target#*/}"
  name="json_commit_${version}_${os}_${arch}"
  binary="json_commit"
  if [ "$os" = windows ]; then
    binary="json_commit.exe"
  fi

  work="$(mktemp -d)"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath \
    -ldflags "-s -w -X github.com/stescobedo92/json_commit/internal/cli.Version=${version}" \
    -o "$work/$binary" .
  cp README.md LICENSE "$work/"

  if [ "$os" = windows ]; then
    (cd "$work" && zip -q "$dist/$name.zip" "$binary" README.md LICENSE)
  else
    tar -C "$work" -czf "$dist/$name.tar.gz" "$binary" README.md LICENSE
  fi
  rm -rf "$work"
  echo "built $name"
done

(cd "$dist" && sha256sum -- * > checksums.txt)
