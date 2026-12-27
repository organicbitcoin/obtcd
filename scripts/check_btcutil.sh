#!/usr/bin/env bash
# Run the same block cache cases through the imports used by each consumer.
# Passing a source file to go test keeps the caller's dependency graph.
set -euo pipefail

cd -- "$(dirname -- "$0")/.."
export GOWORK=off
cases="$PWD/btcutil/block_cache_test.go"
reporter="$PWD/scripts/ci_go_test.py"
for module in . scripts/validation; do
    echo "Testing btcutil through $module"
    (
        cd -- "$module"
        go test -mod=readonly -count=1 -json "$cases" |
            python3 -u "$reporter" --compact --require TestBlockSparseAccess \
                --require 'TestBlockSparseAccess/[0]' --require 'TestBlockSparseAccess/[1]' \
                --require 'TestBlockSparseAccess/[2_0]' --require 'TestBlockSparseAccess/[3_1_4]' \
                --require TestBlockEncodingCaches --require TestEmptyBlockTransactionLookup
    )
done
