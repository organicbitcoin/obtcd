#!/usr/bin/env bash
# Include every Go module on each host. Go selects the platform-specific
# fixtures and the inventory check rejects skipped or omitted tests.
set -euo pipefail

cd -- "$(dirname -- "$0")/.."
export PYTHONUTF8=1

if [[ "${RUNNER_OS:-}" == Windows || "${OS:-}" == Windows_NT ]]; then
    python=python
    required=(--require TestRetryReplace --require TestPeerSnapshotOpenReader)
else
    python=python3
    required=(--require TestQuickWrapperBuildAndExit --require TestDevnetManifestPublication
              --require TestSmokeSharedExpiryHeight)
fi
bash scripts/for_each_go_module.sh --keep-going go test -mod=readonly -json -count=1 -timeout=20m ./... |
    "$python" -u scripts/ci_go_test.py --check-modules default "${required[@]}" \
        --compact --require TestPeerSnapshotConcurrentSave --require TestCreateRetry \
        --require TestNodePeerConfigRetry/linked_path --require TestNodeRegressionConfigRetry/directory_link --require TestNodeAlternateDatabaseNotice \
        --require TestRecoveryCheckpointAppears --require TestInitialCheckpointWriteInterrupt/waiting_for_writer \
        --require TestDiagnosticGenesisOutput --require TestDiagnosticReplyCancellation --require TestDevnetBlockTipHeight \
        --require TestDevnetBlockGenesisBoundary/raw/history --require TestLabWalletExpiryRows --require TestLabWalletExpiryWindow \
        --require TestExpiringAmountTipRestore --require TestBlockRegionIncompleteHeader \
        --require TestNodeConfigFromPath --require TestFlatFileReaderHandoff/prune=true --require TestFlatFileReaderCapacity \
        --require TestFlatFileReaderReopen/different_block --require TestFlatFileReaderReopen/region --require TestBlockRegionBatchSnapshot \
        --require TestNodeExplicitDefaultPath --require TestConfigFileReadFailure/file_as_parent \
        --require TestManagerColdRetry --require TestManagerOfflineStorageRetry --require TestManagerInitialTipInterrupt \
        --require TestManagerCreationWriteRetry --require TestManagerShutdownBeforeCreation --require TestManagerRequiresTipBeforeChangingRows \
        --require TestRecoveryAnchorInterrupt --require TestUtxoReplayReadRetry/spent_input --require TestUtxoReadBatchInterrupt --require TestUtxoReplayInputInterrupt \
        --require TestPoolSizeTransitions --require TestPoolSizeWitnessRemoval --require TestPoolSizeConcurrentSnapshot --require TestMempoolInfoSnapshot \
        --require TestStatusSnapshotCancellation --require TestStatusPeerCounts --require TestStatusGenesisHeaderTime --require TestStatusForkSummary --require TestChainTipsReplaceSnapshot \
        --require TestFeeSnapshotCompatibility --require TestFeeRestoreOwnsObservations --require TestFeeRollbackReleasesSamples \
        --require TestExpiryRPCUnpublishedStats --require TestEmptyAmountPageRequiresMappings --require TestPublishedMappingPresence \
        --require TestMemWalletPaymentResult --require TestMemWalletChangeFee --require TestBlockSparseAccess --require TestBlockEncodingCaches \
        --require TestFirstRunConfigPublication --require TestClientConfigPublication --require TestNodeConfigSampleRetry \
        --require TestNodeLogDataRetry/metadata --require TestNodeLogBlockRestart --require TestExpiringScanCompletion/empty \
        --require TestPublishReportReplacesCompleteFile --require TestGenesisSuccessStatus --require TestOfflineDirectoryIsLiteral \
        --require TestStorageCapacityErrors --require TestPruneRecoveryIncompleteScan \
        --require TestCacheFlushRetriesAfterSyncFailure --require TestFlatFileFirstAppend \
        --require TestCacheMetadataInitializationRetry --require TestCacheMetadataWriteErrors/commit \
        --require TestCacheBlockWriteRetry/cached_rows_across_rollover --require TestCacheCloseAtCapacity/rollover \
        --require TestUtxoCacheStaleFlush --require TestUtxoCacheFlushBase/missing --require TestUtxoRecoveryTarget/replay \
        --require TestNodeMainDirectoryRetry --require TestNodeStartupListenerRetry/rpc \
        --require TestOBTCSubsidySchedule/obtcmainnet --require TestCoinbaseHeightRoundTrip/32768 \
        --require TestSolveBlockFinalNonce/cross_signed_boundary --require TestSolveBlockFinalNonce/offset_wraps \
        --require TestCacheRangeAcrossFlush --require TestCursorDeleteAcrossLayers/gfedcba \
        --require TestNodeMainProfileDirectoryRetry/network --require TestNodeMainDatabaseProfileRetry/linked_block \
        --require TestRestoredBranchSelection/ancestor --require TestRestoredBranchSelection/live_parent \
        --require TestBranchStatusWriteFailure/reconsider --require TestScheduledShutdownWriteRecovery/UTXO_flush \
        --require TestScheduledShutdownWriteRecovery/fee_estimator --require TestFeeWindowColdRestart \
        --require TestPublishedStatsRetry/outputs_without_keys --require TestLegacyStatsMappingAudit/short_expiry/Init \
        --require TestHashRateIntervals --require TestGBTGenerationClockRollback \
        --require TestGBTLongPollAfterDeadline/clock_stepped_back --require TestGBTLongPollClockRecovery \
        --require TestGBTLongPollReadRetry/value_true --require TestGBTLongPollReadRetry/value_false \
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
        --require TestExpiryStatsWithTip --require TestExpiryRPCStatsReportedTip \
        --require TestExpiryIndexStatsBlockIdentity --require TestRPCExportStatisticsBranch \
        --require TestStatusIndexBlock/other_branch --require TestIndexStatisticsBlock/different_branch \
        --require TestNodeMainDatabaseProfileRetry/block_file --require TestNodeMainGenerationRestart \
        --require TestExpiringRequestBounds --require TestExpiringCursorProgress \
        --require TestExpiringRowOrder --require TestRPCExportExpiryKeyCounts \
        --require TestInterruptedClearReadFailure --require TestExpirySchemaUpgradeRecovery \
        --require TestFastRebuildSourceAtReset --require TestExpiryClearMarkerIntegrity \
        --require TestNodeExpiryTipRecovery --require TestNodeExpiryBatchRestart \
        --require TestNodeExpiryTipRecovery/missing_version --require TestExpiryMissingSchema/only_mappings/create \
        --require TestRebuildAmountSourceBranch/same_height --require TestExpiryCreateBeforeReindexShutdown \
        --require TestExpiryRebuildRestart/publication --require TestExpiryRebuildSameSizeRetry \
        --require TestExpiryRebuildWriterStop/publish_writer --require TestExpiryRebuildReplaced/shadow/cleanup \
        --require TestExpiryRebuildMetadataChange/partial_counters --require TestExpiryRebuildBatchBoundaries \
        --require TestIncrementalCatchUpCommit/commit_failed --require TestIncrementalCatchUpRequiresEmptyParent/partial_rows \
        --require TestExpiryIndexTipPair/missing_height --require TestShadowRechecksDestination/cleanup_clear \
        --require TestExpiryResumeMarkerChanged --require TestExpiryClearDeleteRetry \
        --require TestExpiryClearMetadataRetry --require TestExpiryClearStopDuringReset \
        --require TestExpiryResumeMarkerChanged/counter_restored --require TestExpiryBenchmarkBlocks \
        --require TestExpiryClearStopDuringBatch/final_counters --require TestExpiryClearVersionChanged \
        --require TestExpiryFastClearResetChanged --require TestExpiryReplacementKeyCount \
        --require TestExpiryClearMissingBucket --require TestExpiryFreshClearRestoresLayout \
        --require TestExpiryClearLayoutRollback --require TestNodeMainPeerProfileRetry \
        --require TestPublishConcurrentWriters --require TestPeerSnapshotBlocked/not_directory \
        --require TestPeerSnapshotDirectoryRetry --require TestRPCExportWriteRetry --require TestExportRowAmountBoundary \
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
        --require TestVerifyChainTipChange --require TestRPCBlockLookupIdentity --require TestNodeFeeWindowRestart --require TestNodePaidFeeRestart --require TestFeeWindowTip \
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
        --require TestActionWaitForInheritedPipe --require TestGetChainTips \
        --require TestRescanFilterSnapshot --require TestRescanDetachedDuringRead \
        --require TestRescanChunkProgress --require TestRescanFilterCancellation/outputs \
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
        --require TestShadowHistoricalSource --require TestExportCommand \
        --require TestRPCExportExpiryWindow/second_page --require TestReportedExpiryWindow/later_row \
        --require TestRehearsalCLI --require TestShadowCommand --require TestSingleCause \
        --require TestHarnessNodeFailure --require TestHarnessChildIgnoresInterrupt \
        --require TestHarnessRegistryWhileDraining/single --require TestHarnessRegistryWhileDraining/all \
        --require TestMemWalletConnectSequence --require TestMemWalletReplacementIdentity \
        --require TestHarnessWalletOwnsQueuedTransactions --require TestWaitForWalletReplacement \
        --require TestHeaderPageContinuity --require TestRescanBlockRequestOrder \
        --require TestHarnessTearDownAllFailures --require TestOperatorBranchTransactionRetry
