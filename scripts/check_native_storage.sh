#!/usr/bin/env bash
# Run the default Go build on each native host. Windows uses a package
# list because the Unix operator fixtures require shell file descriptors.
set -euo pipefail

cd -- "$(dirname -- "$0")/.."
export PYTHONUTF8=1

if [[ "${RUNNER_OS:-}" == Windows || "${OS:-}" == Windows_NT ]]; then
    python=python
    packages=(
        ./database/... ./mempool ./netsync ./blockchain/... ./mining/... ./wire ./btcjson ./rpcclient .
        ./chaincfg ./cmd/btcctl ./cmd/internal/... ./cmd/addblock ./cmd/findcheckpoint
        ./cmd/obtc-utxo-export ./cmd/obtc-reap-param-scan
        ./cmd/obtc-fork-rehearsal ./cmd/obtc-expiryindex-shadow
        ./integration ./integration/rpctest ./internal/...
        ./addrmgr ./connmgr ./peer ./txscript ./cmd/devnetsim
        ./scripts/validationfile ./scripts/validationrpc
    )
    command=(go test -mod=readonly -json -count=1 -timeout=10m "${packages[@]}")
    inventory=(--check-packages "${packages[@]}")
else
    python=python3
    command=(bash scripts/for_each_go_module.sh go test -mod=readonly -json -count=1 -timeout=20m ./...)
    inventory=(--check-modules default)
fi
"${command[@]}" |
    "$python" -u scripts/ci_go_test.py "${inventory[@]}" \
        --require TestStorageCapacityErrors --require TestPruneRecoveryIncompleteScan \
        --require TestCacheFlushRetriesAfterSyncFailure --require TestFlatFileFirstAppend \
        --require TestInventoryBlockWriteRetry --require TestOrphanFailureLimit \
        --require TestInventoryHandoffStorageFailure --require TestOrphanTransactionStorageFailure \
        --require TestDisconnectedTransactionStorageFailure --require TestGenerateRetriesChangedParent \
        --require TestForkPointReadRetry --require TestConnectStatusRollback \
        --require TestDetachRecoveryRecords --require TestReplayRecoveryRecords \
        --require TestDetachRecoveryCoins --require TestDetachGenesisCheckpoint \
        --require TestDetachWritesRestoredOutputOnce --require TestRecoveryMarkerBranch \
        --require TestStartupTransactionTotals --require TestDetachTransactionTotals \
        --require TestReplayEarlierInput --require TestNodeDetachRecoveryRestart \
        --require TestNodeCheckpointRestart/anchor --require TestNodeCheckpointRestart/replay \
        --require TestNodeCheckpointRestart/journal --require TestReplayRecoveryRecords/after_flush \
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
        --require TestCheckpointSnapshotTip --require TestGenesisCheckpointTable --require TestDirectExportTipCoins \
        --require TestRunConfiguredNode --require TestOBTCCandidateRules --require TestDeploymentEffectiveHeight \
        --require TestOrphanTransactionStorageFailure/fatal_pause --require TestOrphanTransactionStorageFailure/fatal_queue \
        --require TestOrphanTransactionStorageFailure/transient_pause --require TestDisconnectedTransactionStorageFailure/queued \
        --require TestDisconnectedTransactionStorageFailure/before_start --require TestInformationalCommands/--help \
        --require TestChainSnapshotBlocks --require TestBlockTransactionEntries --require TestBatchLegacyGetBlock \
        --require TestUTXOReadCompletion --require TestInitialCheckpointWriteInterrupt --require TestReplayFlushInterrupt \
        --require TestNodeMainDatabaseRestore --require TestNodeMainBlockFileFlushFailure \
        --require TestNodeMainUpgradeRetry --require TestNodeMainReuseMaintenance \
        --require TestNodeMainOutputRetry --require TestNodeMainLoggingRetry \
        --require TestNodeMainDropPreflight/transaction --require TestNodeMainDropPreflight/filter \
        --require TestDropMissingTipsRetry --require TestResumeDropChecksAllMarkers \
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
        --require TestHarnessRegistryWhileDraining/single --require TestHarnessRegistryWhileDraining/all \
        --require TestMemWalletConnectSequence --require TestMemWalletReplacementIdentity \
        --require TestHarnessWalletOwnsQueuedTransactions --require TestWaitForWalletReplacement \
        --require TestHeaderPageContinuity --require TestRescanBlockRequestOrder \
        --require TestHarnessTearDownAllFailures --require TestOperatorBranchTransactionRetry
