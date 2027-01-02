#!/usr/bin/env bash
# Test the experimental build matrix independently of the untagged jobs.
set -euo pipefail
umask 077
cd -- "$(dirname -- "$0")/.."
export GOWORK=off
case "$(go env GOHOSTOS)" in
    darwin|linux) ;;
    *) echo "Shared storage tests require Linux or macOS" >&2; exit 1 ;;
esac
export GOOS="$(go env GOHOSTOS)" GOARCH="$(go env GOHOSTARCH)"
unset OBTC_SHARED_INPUT OBTC_SHARED_SHA256 OBTC_SHARED_FRESH OBTC_GENESIS_CHILD_PHASE OBTC_PRUNE_FAULT_STEP
shared=(
    --require TestSharedLifecycle --require TestSharedRollbackPreflight
    --require TestSharedCreationInterrupted/pre-genesis
    --require TestSharedCreationInterrupted/before-index
    --require TestSharedCreationInterrupted/post-genesis
    --require TestSharedCreationInterrupted/rechecked
    --require TestSharedCreationInterrupted/published
    --require TestSharedCreationExclusive/two-creators
    --require TestSharedRefusePartialGenesis/after-genesis
    --require TestSharedFirstStartRetry/shared --require TestSharedFirstStartRetry/ordinary
    --require TestSharedContinuousMining/shared --require TestSharedContinuousMining/ordinary
    --require TestSharedMixedRoutes --require TestSharedRouteErrors
    --require TestSharedLayout --require TestSharedLayoutSize --require TestSharedCacheBudget
    --require TestSharedTopK --require TestSharedMinerPrefix --require TestSharedMinerPrefix/rpc
    --require TestSharedMinerPrefix/bad-route --require TestSharedInvalidParts
    --require TestSharedReadViews --require TestSharedCheckpointRetry
    --require TestSharedCheckpointReaders/commit --require TestSharedCheckpointReaders/retry
    --require TestSharedCheckpointPrune --require TestSharedCheckpointOverlay
    --require TestSharedManifestFailure/sync --require TestSharedManifestFailure/write
    --require TestSharedManifestFailure/short --require TestSharedManifestSetMeta
    --require TestSharedManifestCompaction --require TestSharedManifestGuard
    --require TestSharedManifestPrune --require TestSharedManifestClose
    --require TestSharedCheckpointSync --require TestSharedPointCache
    --require TestSharedPointCacheBound --require TestSharedPointCacheConcurrent
    --require TestSharedPointCacheCorruption/root --require TestSharedPointCacheCorruption/child
    --require TestSharedPointCacheCorruption/missing --require TestSharedPointCacheCorruption/route
    --require TestSharedLateCheckpoint --require TestSharedTransitionErrors
    --require TestSharedRejectCorruptStore --require TestSharedREAPDispute
    --require FuzzSharedRows
)
snapshot=(--require TestSnapshotContinuousMining --require TestSnapshotLifecycle
          --require TestSnapshotInterruptAndExclusivePublish)
required=(--require TestPublishNewDir --require TestSetGenerateRPCWorkers)
mode=default
flags=(-mod=readonly -count=1 -p 2)
case "${1:-}" in
    shared)
        tags=obtcshared
        required+=("${shared[@]}")
        bash scripts/for_each_go_module.sh --keep-going go mod tidy -diff
        ;;
    snapshot)
        tags=obtcsnapshot
        required+=("${snapshot[@]}")
        ;;
    combined)
        tags=obtcshared,obtcsnapshot
        required+=("${shared[@]}" "${snapshot[@]}")
        export CGO_ENABLED=1 GORACE="halt_on_error=1 atexit_sleep_ms=0"
        mode=race
        flags+=(-race)
        ;;
    prune)
        # Use the actual 1536 MiB threshold and file sizes. The temporary
        # directory owns all blocks, stopped backups and child processes.
        scratch=$(mktemp -d "${TMPDIR:-/tmp}/obtc-prune.XXXXXXXX")
        trap 'rm -rf -- "$scratch"' EXIT
        export TMPDIR="$scratch"
        # The original, a stopped backup and a recovery copy can coexist.
        # Fail before creating any large files on a constrained filesystem.
        python3 - "$scratch" <<'PYSPACE'
import shutil
import sys
free = shutil.disk_usage(sys.argv[1]).free
if free < 8 * 1024**3:
    sys.exit(f"Prune tests require 8 GiB free in TMPDIR, found {free / 1024**3:.2f} GiB")
PYSPACE
        tags=obtcshared,obtcprunetest
        required+=("${shared[@]}" --require TestSharedRollingPrune
            --require TestSharedSpendPrunedOutput --require TestSharedPruneBackupRecovery)
        for phase in staged pending-delete removed undo-staged undo-committed; do
            required+=(--require "TestSharedPruneInterruption/$phase")
        done
        # Every package that gains tagged tests must run, not just appear
        # in -coverpkg. Keep execution and coverage on the same list.
        packages=(. ./blockchain/expiryindex ./database/ffldb ./internal/pathutil ./internal/sharedutxo ./blockchain)
        profile="$scratch/shared-coverage.txt"
        go test -mod=readonly -p 2 -count=1 -tags="$tags" -timeout=45m -json \
            -covermode=atomic -coverprofile="$profile" -coverpkg="$(IFS=,; echo "${packages[*]}")" \
            "${packages[@]}" |
            python3 -u scripts/ci_go_test.py --check-tag "$tags" "${required[@]}" --compact
        python3 scripts/shared_coverage.py "$profile" "$tags" "${packages[@]}" |
            tee "$scratch/shared-coverage.md"
        if [[ -n "${OBTC_COVERAGE_OUTPUT:-}" ]]; then
            mkdir -m 700 -- "$OBTC_COVERAGE_OUTPUT"
            cp "$profile" "$scratch/shared-coverage.md" "$OBTC_COVERAGE_OUTPUT/"
        fi
        exit 0
        ;;
    fuzz)
        go test -mod=readonly -count=1 -tags=obtcshared -run '^$' \
            -fuzz '^FuzzSharedRows$' -fuzztime=210s -parallel=2 -timeout=10m ./internal/sharedutxo
        exit 0
        ;;
    *) echo "Expected shared, snapshot, combined, prune or fuzz" >&2; exit 2 ;;
esac

# A root-level go test ./... would omit nested modules, including validation.
bash scripts/for_each_go_module.sh --keep-going go test "${flags[@]}" -tags="$tags" -timeout=30m -json ./... |
    python3 -u scripts/ci_go_test.py --check-modules "$mode" --module-tags "$tags" \
        "${required[@]}" --compact
