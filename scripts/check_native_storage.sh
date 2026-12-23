#!/usr/bin/env bash
# Run the platform's complete storage and sync suites, including the
# host-specific file operations and disk error codes selected by Go.
set -euo pipefail

cd -- "$(dirname -- "$0")/.."
python=python3
if [[ "${RUNNER_OS:-}" == Windows ]]; then python=python; fi
export PYTHONUTF8=1

packages=(
    ./database/... ./mempool ./netsync ./blockchain/... ./mining/... ./wire ./btcjson ./rpcclient .
    ./cmd/internal/... ./cmd/addblock ./cmd/findcheckpoint
    ./cmd/obtc-utxo-export ./cmd/obtc-reap-param-scan
    ./cmd/obtc-fork-rehearsal ./cmd/obtc-expiryindex-shadow
    ./integration/rpctest ./internal/...
)
go test -mod=readonly -json -count=1 -timeout=10m "${packages[@]}" |
    "$python" -u scripts/ci_go_test.py --check-packages "${packages[@]}" \
        --require TestStorageCapacityErrors --require TestPruneRecoveryIncompleteScan \
        --require TestCacheFlushRetriesAfterSyncFailure --require TestFlatFileFirstAppend \
        --require TestInventoryBlockWriteRetry --require TestOrphanFailureLimit \
        --require TestInventoryHandoffStorageFailure --require TestOrphanTransactionStorageFailure \
        --require TestDisconnectedTransactionStorageFailure --require TestGenerateRetriesChangedParent \
        --require TestForkPointReadRetry --require TestConnectStatusRollback \
        --require TestExpiryReorgPreflightRetry --require TestBranchStatusWriteFailure \
        --require TestPruneStoredTip --require TestPruneInterruptedReattach \
        --require TestPruneInfoReadRetry --require TestPruneInfoConcurrentCommit --require TestPruneInfoSideBranch \
        --require TestChainInfoPruneHeight --require TestRPCPruneReadRetry --require TestRandomUint64 \
        --require TestNetworkHashPSShutdown --require TestMiningInfoRateAcrossReorg \
        --require TestFlatFileActiveWriter --require TestFlatFileRollbackPrefix \
        --require TestReconcileCursorBehindIndex --require TestReconcileLocationKey \
        --require TestRebuildStorageCapacity --require TestManagerInitResume \
        --require TestManagerShutdownWhileWaitingForWriter --require TestManagerCommitTip --require TestIndexReadCompletion \
        --require TestReapPrefixReadCompletion --require TestOrphanSiblingWriteRetry \
        --require TestGetTxOutDuringConfirmation --require TestGetTxOutTipChange \
        --require TestRawTransactionDuringConfirmation --require TestAddressHistoryDuringConfirmation \
        --require TestTransactionQueriesDuringBranchChange --require TestAddressPageIndexFailure \
        --require TestBatchTransactionIdentity --require TestExpiryIndexStatsReplies --require TestRawTransactionReads \
        --require TestInterruptedClearReadFailure --require TestExpirySchemaUpgradeRecovery \
        --require TestNewerExpirySchemaPreserved --require TestShadowResetRecovery --require TestNodeExpirySchemaRestart \
        --require TestStartupAtomicRecordRepair --require TestStartupStorageVersions --require TestStartupPreservesIncompleteChainState \
        --require TestBlockSnapshotReadFailure --require TestGenesisStartupInterrupt --require TestGenesisRecordRollback \
        --require TestUTXOUpgradeRestart --require TestUTXOUpgradeWaitingForWriter --require TestUtxoRecoveryMarkerInterrupt \
        --require TestUTXOSnapshotRequiresCompletedMigration --require TestDirectExportInterruptedMigration \
        --require TestShadowResetDuringSourceMigration --require TestShadowResetPreservesPartialNodeState \
        --require TestNodeReindexSourceRecovery --require TestReindexExpiryWaitingForWriter \
        --require TestNodeForkSwitchRestart --require TestNodeOptionalIndexRepair \
        --require TestOptionalIndexWriteRollback --require TestTxIndexResumePoint --require TestFilterIndexResumePoint \
        --require TestGetTxOutSameBlockSpend --require TestProcessBlockFinalMembership \
        --require TestBlockLocationIdentity --require TestPendingBlockBufferReuse --require TestStoreBlockAfterBufferReuse \
        --require TestGetTxOutInterruptedRead --require TestGetBlockInterruptedRead --require TestAddressQueryStopsBetweenParents \
        --require TestVerifyChainTipChange --require TestRPCBlockLookupIdentity --require TestNodeFeeWindowRestart --require TestFeeWindowTip \
        --require TestOfflineForkMappings --require TestRebuildRechecksNodeSnapshotOnPublish \
        --require TestPruneInfoTipMappings --require TestChainInfoWaitingForWriter \
        --require TestAddBlockCLISmoke --require TestImportResume --require TestFindCheckpointCandidates \
        --require TestImportDetachedRecord --require TestImportResumesStoredBlock --require TestImportCompletionWaitsForFlush \
        --require TestBlockRegionReadPlan --require TestTransactionResumeLocations --require TestAddressIndexResumePoint \
        --require TestAddressTailSpansLevels --require TestIndexDisconnectLocations --require TestFilterResumeContents \
        --require TestReindexSourceAtCommit --require TestNodeReindexOptionalStartupFailure \
        --require TestTipSpendJournalRecovery --require TestNodeTipJournalRestart --require TestReplaySpendJournal \
        --require TestRecoveryTipCoins --require TestCheckpointSameBlockSpends --require TestRecoveryCheckpointAnchor \
        --require TestNodeMainDatabaseRestore --require TestNodeMainBlockFileFlushFailure \
        --require TestNodeProcessRestart --require TestNodeBranchRestart --require TestNodeCheckpointRestart \
        --require TestNodeInterruptedBranchRestart --require TestNodeCheckpointReindex \
        --require TestNodeOfflineIndexCatchup --require TestNodeOptionalExpirySelection \
        --require TestNodePrunedExpiryRestart --require TestNodeResumeFilterDrop \
        --require TestNodeRefundHistoryRestart --require TestWebsocketStopReply \
        --require TestShutdownRPCBranchChange --require TestShutdownRPCDrainBranch \
        --require TestRPCBranchStorageRetry --require TestRPCBranchStorageShutdown \
        --require TestRPCTransactionStorageShutdown --require TestRPCStorageFailureBeforeStop \
        --require TestStorageShutdownRPCDrainBranch --require TestFinalCheckpointStopsBranchChanges \
        --require TestSubmitBlockStorageRetry --require TestSendRawTransactionStorageRetry \
        --require TestFinishOutputFile --require TestPublishPairRollback \
        --require TestDirectExportCloseFailure --require TestExportManifestFailure \
        --require TestPreviewSummaryFailure --require TestExportOutputFailure --require TestRPCExportIntermediateTip \
        --require TestRehearsalCLI --require TestShadowCommand --require TestSingleCause \
        --require TestHarnessNodeFailure --require TestHarnessChildIgnoresInterrupt \
        --require TestHarnessTearDownAllFailures --require TestOperatorBranchTransactionRetry
