#!/usr/bin/env bash
# Run from one module root. A directory pattern in -coverpkg also matches
# dependencies replaced by nested directories. Use the exact go list output
# to retain cross-package hits without counting a nested module twice.
set -euo pipefail

packages=$(go list -mod=readonly ./... | paste -sd, -)
if [[ -z "$packages" ]]; then
    echo "No packages selected for coverage in $PWD" >&2
    exit 1
fi
exec "$@" -count=1 -timeout=20m -coverprofile=coverage.txt -covermode=atomic \
    -coverpkg="$packages" ./...
