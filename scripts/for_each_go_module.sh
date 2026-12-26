#!/usr/bin/env bash
# Run a command once at each repository module root. The explicit list avoids
# entering local caches, vendored projects or nested test fixtures.
set -euo pipefail

keep_going=false
if [[ ${1:-} == --keep-going ]]; then
    keep_going=true
    shift
fi
if [[ $# == 0 ]]; then
    echo "Expected a command to run in each Go module" >&2
    exit 2
fi

cd "$(dirname "$0")/.."
status=0
for module in . btcec btcutil btcutil/psbt chaincfg/chainhash scripts/validation v2transport; do
    if [[ ! -f "$module/go.mod" ]]; then
        echo "Missing module manifest $module/go.mod" >&2
        code=1
    else
        echo "Go module $module"
        if (cd "$module" && "$@"); then
            continue
        else
            code=$?
        fi
        echo "Command failed in Go module $module (exit $code)" >&2
    fi
    if [[ $keep_going != true || $code -ge 128 ]]; then
        exit "$code"
    fi
    if [[ $status == 0 ]]; then
        status=$code
    fi
done
exit "$status"
