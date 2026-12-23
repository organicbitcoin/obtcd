#!/usr/bin/env bash
# Run the platform's complete storage and sync suites, including the
# host-specific file operations and disk error codes selected by Go.
set -euo pipefail

cd -- "$(dirname -- "$0")/.."
python=python3
if [[ "${RUNNER_OS:-}" == Windows ]]; then python=python; fi
export PYTHONUTF8=1

packages=(./database/... ./mempool ./netsync ./blockchain/indexers ./blockchain/expiryindex .)
go test -mod=readonly -json -count=1 -timeout=10m "${packages[@]}" |
    "$python" -u scripts/ci_go_test.py --check-packages "${packages[@]}" \
        --require TestStorageCapacityErrors --require TestPruneRecoveryIncompleteScan \
        --require TestCacheFlushRetriesAfterSyncFailure --require TestFlatFileFirstAppend \
        --require TestInventoryBlockWriteRetry --require TestOrphanFailureLimit \
        --require TestFlatFileActiveWriter --require TestReconcileCursorBehindIndex \
        --require TestRebuildStorageCapacity --require TestManagerInitResume \
        --require TestNodeMainDatabaseRestore --require TestNodeMainBlockFileFlushFailure \
        --require TestSubmitBlockStorageRetry --require TestSendRawTransactionStorageRetry
