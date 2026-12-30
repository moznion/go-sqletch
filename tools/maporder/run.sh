#!/usr/bin/env bash
# Runs the map-order check on the sqletch module (README.md). Run from
# anywhere; arguments replace the default package pattern.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"
bin="$(mktemp -d)/maporder"

go build -C "$here" -o "$bin" ./cmd/maporder
cd "$root"
if [ "$#" -eq 0 ]; then set -- ./...; fi
go vet -vettool="$bin" -tags devdb "$@"
