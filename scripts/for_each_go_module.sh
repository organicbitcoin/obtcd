#!/usr/bin/env bash
# Run a command once at each repository module root. The explicit list avoids
# entering local caches, vendored projects or nested test fixtures.
set -euo pipefail

if [[ $# == 0 ]]; then
    echo "Expected a command to run in each Go module" >&2
    exit 2
fi

cd "$(dirname "$0")/.."
for module in . btcec btcutil btcutil/psbt chaincfg/chainhash scripts/validation v2transport; do
    if [[ ! -f "$module/go.mod" ]]; then
        echo "Missing module manifest $module/go.mod" >&2
        exit 1
    fi
    echo "Go module $module"
    (cd "$module" && "$@")
done
