#!/usr/bin/env bash
# Runs the map-order check on the sqletch module (README.md). Run from
# anywhere; arguments replace the default package pattern.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"
bin="$(mktemp -d)/maporder"

# Built for the host, also when the caller checks another GOOS/GOARCH.
GOOS= GOARCH= go build -C "$here" -o "$bin" ./cmd/maporder
cd "$root"
if [ "$#" -eq 0 ]; then set -- ./...; fi
go vet -vettool="$bin" -tags devdb "$@"
