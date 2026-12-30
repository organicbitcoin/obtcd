# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC
# license that can be found in the LICENSE file.

"""Exercise the local CI runner in a throwaway checkout with stub tools."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[1]
SCRIPT_PATHS = (
    "devnet-up.sh",
    "phase6/run_testnet_node.sh",
    "phase6/collect_validation_snapshot.sh",
    "phase6/seed_preflight.sh",
    "phase6/gen_testnet_conf.sh",
    "validation/testnet_smoke.sh",
    "validation/quick_validate.sh",
    "validation/demo.sh",
    "validation/devnet_replay_audit.sh",
    "validation/devnet_sim_smoke.sh",
    "validation/run_tool.sh",
)
TOOL = """#!/usr/bin/env bash
set -eu
name=${0##*/}
if [[ "$name" == git ]]; then
    printf '%s\\n' "$PWD"
    exit 0
fi
if [[ "$*" == "-u scripts/ci_go_test.py "* ]]; then
    # Drain the producer before logging the long list of required tests.
    # Otherwise its writes can interleave with a module's command line.
    cat
fi
printf '%s %s\\n' "$name" "$*" >> "$CALLS"
if [[ -n "$FAIL_AT" && ( "$name $*" == "$FAIL_AT"* || "$PWD" == "$FAIL_AT" ) ]]; then
    echo "fixture failure at $name" >&2
    exit 23
fi
if [[ "$name $*" == "go version" ]]; then
    echo 'go version go1.24.0 test/fixture'
fi
"""


class RunnerTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="ci runner ")
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.scripts = self.root / "scripts"
        self.calls = self.root / "calls"
        self.tmp = self.root / "temp"
        self.tmp.mkdir()
        self.bin = self.root / "bin"
        self.bin.mkdir()
        for name in ("make", "git", "go", "gofmt", "docker", "python3", "python"):
            self.install(self.bin / name, TOOL)
        for name in SCRIPT_PATHS:
            self.install(self.scripts / name, "#!/usr/bin/env bash\nexit 0\n")
        for name in ("ci-validate.sh", "for_each_go_module.sh", "check_script_entrypoints.sh",
                     "check_native_storage.sh"):
            shutil.copy(ROOT / "scripts" / name, self.scripts)
        for module in (".", "btcec", "btcutil", "btcutil/psbt", "chaincfg/chainhash",
                       "scripts/validation", "v2transport"):
            base = self.root / module
            base.mkdir(parents=True, exist_ok=True)
            (base / "go.mod").touch()
        workflow_dir = self.root / ".github" / "workflows"
        workflow_dir.mkdir(parents=True)
        for name in ("main.yml", "dimagespub.yml"):
            shutil.copy(ROOT / ".github" / "workflows" / name, workflow_dir)

    @staticmethod
    def install(path, contents):
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(contents, encoding="utf-8")
        path.chmod(0o700)

    def invoke(self, fail="", *args, runner_os="Linux"):
        env = {
            "PATH": f"{self.bin}:/usr/bin:/bin",
            "TMPDIR": str(self.tmp),
            "OBTC_GO_CACHE_ROOT": str(self.root / "cache"),
            "FAIL_AT": fail,
            "RUNNER_OS": runner_os,
            "CALLS": str(self.calls),
        }
        self.calls.write_text("", encoding="utf-8")
        return subprocess.run(
            ["bash", "scripts/ci-validate.sh", *args], cwd=self.root, env=env,
            text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=30,
        )

    def test_passing_commands(self):
        run = self.invoke("", "--quick")
        self.assertEqual(run.returncode, 0, run.stdout)
        self.assertIn("All selected local workflow simulations passed", run.stdout)
        calls = self.calls.read_text(encoding="utf-8")
        for target in ("unit-cover", "unit-race", "check-chain-recovery"):
            self.assertIn(f"make {target} GOTEST=go test -json", calls)
        for mode in ("cover", "race"):
            self.assertIn(f"python3 -u scripts/ci_go_test.py --check-modules {mode}", calls)
        self.assertIn("--require TestFullBlocks --require TestSingleExpiryKeyTheoreticalMaxPressure", calls)
        self.assertIn("--require TestNodeRefundHistoryRestart", calls)
        self.assertIn("make check-expiry-benchmarks", calls.splitlines())
        self.assertIn("make check-test-snapshot", calls.splitlines())
        self.assertIn("make check-shared-utxo", calls.splitlines())
        self.assertIn("make unit-rpctest", calls.splitlines())
        self.assertIn("make unit-rpctest-race", calls.splitlines())
        self.assertIn("make check-operator-tests", calls)
        self.assertIn("make check-python-tests", calls)
        self.assertIn("python3 scripts/ci_coverage.py", calls)
        workflow = self.root / ".github" / "workflows" / "main.yml"
        workflow_text = workflow.read_text(encoding="utf-8")
        self.assertIn("run: make check-python-tests", workflow_text)
        self.assertIn("make check-release-upgrade", calls.splitlines())
        upgrade = workflow_text.split("  release-upgrade:\n", 1)[1].split("\n  test-cover:", 1)[0]
        self.assertIn("fetch-depth: 0", upgrade)
        self.assertIn("run: make check-release-upgrade", upgrade)
        self.assertIn("run: make check-btcutil", workflow_text)
        self.assertIn("make check-btcutil", calls.splitlines())
        self.assertIn("if: ${{ !cancelled() && steps.setup.outcome == 'success' }}\n"
                      "        run: make check-go-workspace", workflow_text)
        self.assertIn("make check-go-workspace", calls.splitlines())
        self.assertIn("make check-local-rpctest", calls.splitlines())
        self.assertIn("if: ${{ !cancelled() && steps.setup.outcome == 'success' }}\n"
                      "        run: make check-local-rpctest", workflow_text)
        for text in (calls, workflow_text):
            self.assertIn("go test -mod=readonly -json -count=1 ./chaincfg ./wire", text)
            self.assertIn("--check-packages ./chaincfg ./wire", text)
            self.assertNotIn("go run ", text)
        for scenario in ("TestIsOBTC", "TestOBTCForkHeights", "TestOBTCForkHeightValues",
                         "TestOBTCNetworkMagic", "TestBitcoinNetStringer", "TestFullBlocks/reorg-1088",
                         "TestSingleExpiryKeyTheoreticalMaxPressure/outputs-100000",
                         "TestSingleExpiryKeyTheoreticalMaxPressure/outputs-100000/amount_pages",
                         "TestSingleExpiryKeyTheoreticalMaxPressure/outputs-100000/candidate_order",
                         "TestNodeRefundHistoryRestart/rounds-70"):
            self.assertIn("--require " + scenario, calls)
            self.assertIn("--require " + scenario, workflow_text)
        commands = [line.strip() for line in workflow_text.splitlines()]
        self.assertIn("run: make unit-rpctest", commands)
        self.assertIn("run: make unit-rpctest-race", commands)
        self.assertIn("run: make check-expiry-benchmarks", commands)
        suites = ["shared", "snapshot", "combined", "prune", "fuzz", "nodes"]
        storage = workflow_text.split("  test-storage:\n", 1)[1].split("\n  test-obtc:", 1)[0]
        self.assertIn("suite: [" + ", ".join(suites) + "]", storage)
        self.assertIn("fail-fast: false", storage)
        self.assertIn("make check-storage-${{ matrix.suite }}", storage)
        self.assertIn("if-no-files-found: error", storage)
        for suite in suites:
            self.assertIn("make check-storage-" + suite, calls.splitlines())
        for mode in ("cover", "race"):
            self.assertIn(f"unit-{mode} GOTEST='go test -json' | python3 -u scripts/ci_go_test.py --check-modules {mode}", workflow_text)
        for binary in ("btcd", "btcctl"):
            for target in ("linux-amd64", "windows-amd64.exe", "darwin-amd64", "darwin-arm64"):
                self.assertEqual(calls.count(f"/{binary}-{target} "), 1, calls)
        self.assertIn("GOARCH=arm64 go build", workflow_text)
        self.assertIn("lipo -archs", workflow_text)
        self.assertIn("run: bash scripts/check_native_storage.sh", workflow_text)
        command = "go test -mod=readonly -json -count=1 -timeout=20m ./..."
        self.assertEqual(calls.count(command), 7, calls)
        self.assertIn("scripts/ci_go_test.py --check-modules default", calls)
        for name in ("TestQuickWrapperBuildAndExit", "TestDevnetManifestPublication", "TestSmokeSharedExpiryHeight",
                     "TestPublishReportReplacesCompleteFile", "TestGenesisSuccessStatus", "TestOfflineDirectoryIsLiteral",
                     "TestStorageCapacityErrors", "TestPruneRecoveryIncompleteScan",
                     "TestCacheFlushRetriesAfterSyncFailure", "TestFlatFileFirstAppend",
                     "TestCacheMetadataInitializationRetry", "TestCacheMetadataWriteErrors/commit",
                     "TestCacheBlockWriteRetry/cached_rows_across_rollover", "TestCacheCloseAtCapacity/rollover",
                     "TestUtxoCacheStaleFlush", "TestUtxoCacheFlushBase/missing", "TestUtxoRecoveryTarget/replay",
                     "TestNodeMainDirectoryRetry", "TestNodeStartupListenerRetry/rpc",
                     "TestOBTCSubsidySchedule/obtcmainnet", "TestCoinbaseHeightRoundTrip/32768",
                     "TestSolveBlockFinalNonce/cross_signed_boundary", "TestSolveBlockFinalNonce/offset_wraps",
                     "TestCacheRangeAcrossFlush", "TestCursorDeleteAcrossLayers/gfedcba",
                     "TestNodeMainProfileDirectoryRetry/network", "TestNodeMainDatabaseProfileRetry/linked_block",
                     "TestRestoredBranchSelection/ancestor", "TestRestoredBranchSelection/live_parent",
                     "TestBranchStatusWriteFailure/reconsider", "TestScheduledShutdownWriteRecovery/UTXO_flush",
                     "TestScheduledShutdownWriteRecovery/fee_estimator", "TestFeeWindowColdRestart",
                     "TestPublishedStatsRetry/outputs_without_keys", "TestLegacyStatsMappingAudit/short_expiry/Init",
                     "TestHashRateIntervals", "TestGBTGenerationClockRollback",
                     "TestGBTLongPollAfterDeadline/clock_stepped_back", "TestGBTLongPollClockRecovery",
                     "TestGBTLongPollReadRetry/value_true", "TestGBTLongPollReadRetry/value_false",
                     "TestInventoryBlockWriteRetry", "TestOrphanFailureLimit",
                     "TestInventoryHandoffStorageFailure", "TestOrphanTransactionStorageFailure",
                     "TestDisconnectedTransactionStorageFailure", "TestGenerateRetriesChangedParent",
                     "TestForkPointReadRetry", "TestConnectStatusRollback",
                     "TestDetachRecoveryRecords", "TestReplayRecoveryRecords",
                     "TestDetachRecoveryCoins", "TestDetachGenesisCheckpoint",
                     "TestDetachWritesRestoredOutputOnce", "TestRecoveryMarkerBranch",
                     "TestStartupTransactionTotals", "TestDetachTransactionTotals",
                     "TestReplayEarlierInput", "TestNodeDetachRecoveryRestart",
                     "TestNodeCheckpointRestart/anchor", "TestNodeCheckpointRestart/replay",
                     "TestNodeCheckpointRestart/journal", "TestReplayRecoveryRecords/after_flush",
                     "TestExpiryReorgPreflightRetry", "TestBranchStatusWriteFailure",
                     "TestPruneStoredTip", "TestPruneInterruptedReattach",
                     "TestPruneInfoReadRetry", "TestPruneInfoConcurrentCommit", "TestPruneInfoSideBranch",
                     "TestChainInfoPruneHeight", "TestRPCPruneReadRetry", "TestRandomUint64",
                     "TestNetworkHashPSShutdown", "TestMiningInfoRateAcrossReorg",
                     "TestFlatFileActiveWriter", "TestFlatFileRollbackPrefix",
                     "TestReconcileCursorBehindIndex", "TestReconcileLocationKey",
                     "TestRebuildStorageCapacity", "TestManagerInitResume",
                     "TestManagerShutdownWhileWaitingForWriter", "TestManagerCommitTip", "TestIndexReadCompletion",
                     "TestReapPrefixReadCompletion", "TestOrphanSiblingWriteRetry",
                     "TestGetTxOutDuringConfirmation", "TestGetTxOutTipChange",
                     "TestRawTransactionDuringConfirmation", "TestAddressHistoryDuringConfirmation",
                     "TestTransactionQueriesDuringBranchChange", "TestAddressPageIndexFailure",
                     "TestBatchTransactionIdentity", "TestExpiryIndexStatsReplies", "TestRawTransactionReads",
                     "TestExpiryStatsWithTip", "TestExpiryRPCStatsReportedTip",
                     "TestExpiryIndexStatsBlockIdentity", "TestRPCExportStatisticsBranch",
                     "TestStatusIndexBlock/other_branch", "TestIndexStatisticsBlock/different_branch",
                     "TestNodeMainDatabaseProfileRetry/block_file", "TestNodeMainGenerationRestart",
                     "TestExpiringRequestBounds", "TestExpiringCursorProgress",
                     "TestExpiringRowOrder", "TestRPCExportExpiryKeyCounts",
                     "TestInterruptedClearReadFailure", "TestExpirySchemaUpgradeRecovery",
                     "TestFastRebuildSourceAtReset", "TestExpiryClearMarkerIntegrity",
                     "TestNodeExpiryTipRecovery", "TestNodeExpiryBatchRestart",
                     "TestExpiryRebuildRestart/publication", "TestExpiryRebuildSameSizeRetry",
                     "TestExpiryRebuildWriterStop/publish_writer", "TestExpiryRebuildReplaced/shadow/cleanup",
                     "TestExpiryRebuildMetadataChange/partial_counters", "TestExpiryRebuildBatchBoundaries",
                     "TestIncrementalCatchUpCommit/commit_failed", "TestIncrementalCatchUpRequiresEmptyParent/partial_rows",
                     "TestExpiryIndexTipPair/missing_height", "TestShadowRechecksDestination/cleanup_clear",
                     "TestExpiryResumeMarkerChanged", "TestExpiryClearDeleteRetry",
                     "TestExpiryClearMetadataRetry", "TestExpiryClearStopDuringReset",
                     "TestExpiryResumeMarkerChanged/counter_restored", "TestExpiryBenchmarkBlocks",
                     "TestExpiryClearStopDuringBatch/final_counters", "TestExpiryClearVersionChanged",
                     "TestExpiryFastClearResetChanged", "TestExpiryReplacementKeyCount",
                     "TestExpiryClearMissingBucket", "TestExpiryFreshClearRestoresLayout",
                     "TestExpiryClearLayoutRollback", "TestNodeMainPeerProfileRetry",
                     "TestPublishConcurrentWriters", "TestPeerSnapshotBlocked/not_directory",
                     "TestPeerSnapshotDirectoryRetry", "TestRPCExportWriteRetry", "TestExportRowAmountBoundary",
                     "TestNewerExpirySchemaPreserved", "TestShadowResetRecovery", "TestNodeExpirySchemaRestart",
                     "TestStartupAtomicRecordRepair", "TestStartupStorageVersions", "TestStartupPreservesIncompleteChainState",
                     "TestBlockSnapshotReadFailure", "TestGenesisStartupInterrupt", "TestGenesisRecordRollback",
                     "TestUTXOUpgradeRestart", "TestUTXOUpgradeWaitingForWriter", "TestUtxoRecoveryMarkerInterrupt",
                     "TestUTXOSnapshotRequiresCompletedMigration", "TestDirectExportInterruptedMigration",
                     "TestShadowResetDuringSourceMigration", "TestShadowResetPreservesPartialNodeState",
                     "TestNodeReindexSourceRecovery", "TestReindexExpiryWaitingForWriter",
                     "TestNodeForkSwitchRestart", "TestNodeOptionalIndexRepair",
                     "TestOptionalIndexWriteRollback", "TestTxIndexResumePoint", "TestFilterIndexResumePoint",
                     "TestGetTxOutSameBlockSpend", "TestProcessBlockFinalMembership",
                     "TestBlockLocationIdentity", "TestPendingBlockBufferReuse", "TestStoreBlockAfterBufferReuse",
                     "TestGetTxOutInterruptedRead", "TestGetBlockInterruptedRead", "TestAddressQueryStopsBetweenParents",
                     "TestVerifyChainTipChange", "TestRPCBlockLookupIdentity", "TestNodeFeeWindowRestart", "TestNodePaidFeeRestart", "TestFeeWindowTip",
                     "TestOfflineForkMappings", "TestRebuildRechecksNodeSnapshotOnPublish",
                     "TestPruneInfoTipMappings", "TestChainInfoWaitingForWriter",
                     "TestAddBlockCLISmoke", "TestImportResume", "TestFindCheckpointCandidates",
                     "TestImportDetachedRecord", "TestImportResumesStoredBlock", "TestImportCompletionWaitsForFlush",
                     "TestBlockRegionReadPlan", "TestTransactionResumeLocations", "TestAddressIndexResumePoint",
                     "TestAddressTailSpansLevels", "TestIndexDisconnectLocations", "TestFilterResumeContents",
                     "TestReindexSourceAtCommit", "TestNodeReindexOptionalStartupFailure",
                     "TestTipSpendJournalRecovery", "TestNodeTipJournalRestart", "TestReplaySpendJournal",
                     "TestRecoveryTipCoins", "TestCheckpointSameBlockSpends", "TestRecoveryCheckpointAnchor",
                     "TestCheckpointSnapshotTip", "TestGenesisCheckpointTable", "TestDirectExportTipCoins",
                     "TestRunConfiguredNode", "TestOBTCCandidateRules", "TestDeploymentEffectiveHeight",
                     "TestOrphanTransactionStorageFailure/fatal_pause", "TestOrphanTransactionStorageFailure/fatal_queue",
                     "TestOrphanTransactionStorageFailure/transient_pause", "TestDisconnectedTransactionStorageFailure/queued",
                     "TestDisconnectedTransactionStorageFailure/before_start", "TestInformationalCommands/--help",
                     "TestChainSnapshotBlocks", "TestBlockTransactionEntries", "TestBatchLegacyGetBlock",
                     "TestUTXOReadCompletion", "TestInitialCheckpointWriteInterrupt", "TestReplayFlushInterrupt",
                     "TestNodeMainDatabaseRestore", "TestNodeMainBlockFileFlushFailure",
                     "TestActionWaitForInheritedPipe", "TestGetChainTips",
                     "TestRescanFilterSnapshot", "TestRescanDetachedDuringRead",
                     "TestRescanChunkProgress", "TestRescanFilterCancellation/outputs",
                     "TestNodeMainUpgradeRetry", "TestNodeMainReuseMaintenance",
                     "TestNodeMainOutputRetry", "TestNodeMainLoggingRetry",
                     "TestNodeMainDropPreflight/transaction", "TestNodeMainDropPreflight/filter",
                     "TestDropMissingTipsRetry", "TestResumeDropChecksAllMarkers",
                     "TestNodeProcessRestart", "TestNodeBranchRestart", "TestNodeCheckpointRestart",
                     "TestNodeInterruptedBranchRestart", "TestNodeCheckpointReindex",
                     "TestNodeOfflineIndexCatchup", "TestNodeOptionalExpirySelection",
                     "TestNodePrunedExpiryRestart", "TestNodeResumeFilterDrop",
                     "TestWebsocketStopReply",
                     "TestShutdownRPCBranchChange", "TestShutdownRPCDrainBranch",
                     "TestRPCBranchStorageRetry", "TestRPCBranchStorageShutdown",
                     "TestRPCTransactionStorageShutdown", "TestRPCStorageFailureBeforeStop",
                     "TestStorageShutdownRPCDrainBranch", "TestFinalCheckpointStopsBranchChanges",
                     "TestSubmitBlockStorageRetry", "TestSendRawTransactionStorageRetry",
                     "TestFinishOutputFile", "TestPublishPairRollback",
                     "TestDirectExportCloseFailure", "TestExportManifestFailure",
                     "TestPreviewSummaryFailure", "TestExportOutputFailure", "TestRPCExportIntermediateTip",
                     "TestShadowHistoricalSource", "TestExportCommand",
                     "TestRPCExportExpiryWindow/second_page", "TestReportedExpiryWindow/later_row",
                     "TestRehearsalCLI", "TestShadowCommand", "TestSingleCause",
                     "TestHarnessNodeFailure", "TestHarnessChildIgnoresInterrupt",
                     "TestHarnessRegistryWhileDraining/single", "TestHarnessRegistryWhileDraining/all",
                     "TestMemWalletConnectSequence", "TestMemWalletReplacementIdentity",
                     "TestHarnessWalletOwnsQueuedTransactions", "TestWaitForWalletReplacement",
                     "TestHeaderPageContinuity", "TestRescanBlockRequestOrder",
                     "TestHarnessTearDownAllFailures", "TestOperatorBranchTransactionRetry"):
            self.assertIn("--require " + name, calls)
        self.assertNotIn("docker", calls)
        self.assertNotIn("--require TestRetryReplace", calls)
        self.assertNotIn("--require TestPeerSnapshotOpenReader", calls)
        for scenario in ("TestPeerSnapshotConcurrentSave", "TestCreateRetry", "TestNodeLogBlockRestart",
                         "TestFirstRunConfigPublication", "TestClientConfigPublication", "TestNodeConfigSampleRetry",
                         "TestNodeLogDataRetry/metadata", "TestExpiringScanCompletion/empty",
                         "TestNodePeerConfigRetry/linked_path", "TestNodeRegressionConfigRetry/directory_link", "TestNodeAlternateDatabaseNotice",
                         "TestRecoveryCheckpointAppears", "TestInitialCheckpointWriteInterrupt/waiting_for_writer",
                         "TestDiagnosticGenesisOutput", "TestDiagnosticReplyCancellation", "TestDevnetBlockTipHeight",
                         "TestDevnetBlockGenesisBoundary/raw/history", "TestLabWalletExpiryRows", "TestLabWalletExpiryWindow",
                         "TestExpiringAmountTipRestore", "TestBlockRegionIncompleteHeader",
                         "TestNodeConfigFromPath", "TestFlatFileReaderHandoff/prune=true", "TestFlatFileReaderCapacity",
                         "TestFlatFileReaderReopen/different_block", "TestFlatFileReaderReopen/region", "TestBlockRegionBatchSnapshot",
                         "TestNodeExplicitDefaultPath", "TestConfigFileReadFailure/file_as_parent",
                         "TestManagerColdRetry", "TestManagerOfflineStorageRetry", "TestManagerInitialTipInterrupt",
                         "TestManagerCreationWriteRetry", "TestManagerShutdownBeforeCreation", "TestManagerRequiresTipBeforeChangingRows",
                         "TestRecoveryAnchorInterrupt", "TestUtxoReplayReadRetry/spent_input", "TestUtxoReadBatchInterrupt", "TestUtxoReplayInputInterrupt",
                         "TestPoolSizeTransitions", "TestPoolSizeWitnessRemoval", "TestPoolSizeConcurrentSnapshot", "TestMempoolInfoSnapshot",
                         "TestStatusSnapshotCancellation", "TestStatusPeerCounts", "TestStatusGenesisHeaderTime", "TestStatusForkSummary", "TestChainTipsReplaceSnapshot",
                         "TestFeeSnapshotCompatibility", "TestFeeRestoreOwnsObservations", "TestFeeRollbackReleasesSamples",
                         "TestExpiryRPCUnpublishedStats", "TestEmptyAmountPageRequiresMappings", "TestPublishedMappingPresence",
                         "TestMemWalletPaymentResult", "TestMemWalletChangeFee", "TestBlockSparseAccess", "TestBlockEncodingCaches"):
            self.assertIn("--require " + scenario, calls)
        for mode in ("cover", "race"):
            for text in (workflow_text, calls):
                self.assertIn(f"--check-modules {mode} --compact", text)

    def test_windows_native_packages(self):
        run = self.invoke("", runner_os="Windows")
        self.assertEqual(run.returncode, 0, run.stdout)
        calls = self.calls.read_text(encoding="utf-8")
        self.assertEqual(calls.splitlines().count("go test -mod=readonly -json -count=1 -timeout=20m ./..."), 7)
        self.assertIn("python -u scripts/ci_go_test.py --check-modules default --require ", calls)
        self.assertIn("--require TestActionWaitForInheritedPipe", calls)
        self.assertIn("--require TestNodeConfigFromPath", calls)
        self.assertIn("--require TestFlatFileReaderReopen/different_block", calls)
        self.assertIn("--require TestBlockRegionBatchSnapshot", calls)
        self.assertIn("--require TestRetryReplace", calls)
        self.assertIn("--require TestUtxoReplayInputInterrupt", calls)
        self.assertIn("--require TestPoolSizeConcurrentSnapshot", calls)
        self.assertIn("--require TestStatusForkSummary", calls)
        self.assertIn("--require TestPeerSnapshotOpenReader", calls)
        self.assertIn("--compact --require TestPeerSnapshotConcurrentSave", calls)
        self.assertIn("--require TestPublishConcurrentWriters", calls)
        self.assertIn("--require TestNodeMainPeerProfileRetry", calls)
        self.assertIn("--require TestExpiryClearMissingBucket", calls)
        self.assertIn("--require TestRecoveryCheckpointAnchor", calls)
        self.assertIn("--require TestPublishReportReplacesCompleteFile", calls)
        self.assertIn("--require TestGenesisSuccessStatus", calls)
        self.assertIn("--require TestOfflineDirectoryIsLiteral", calls)
        self.assertNotIn("--require TestQuickWrapperBuildAndExit", calls)

    def test_native_storage_checks_are_required(self):
        for host, fail in (
            ("Linux", "go test -mod=readonly -json -count=1 -timeout=20m"),
            ("macOS", "python3 -u scripts/ci_go_test.py --check-modules default"),
            ("Windows", "go test -mod=readonly -json -count=1 -timeout=20m"),
            ("Windows", "python -u scripts/ci_go_test.py --check-modules default"),
            ("Windows", str(self.root / "btcutil/psbt")),
        ):
            with self.subTest(host=host, fail=fail):
                run = self.invoke(fail, runner_os=host)
                self.assertNotEqual(run.returncode, 0)
                self.assertIn("  - Build matrix", run.stdout)
                if fail == str(self.root / "btcutil/psbt"):
                    command = "go test -mod=readonly -json -count=1 -timeout=20m ./..."
                    calls = self.calls.read_text().splitlines()
                    self.assertEqual(calls.count(command), 7, calls)
                    reporter = next(i for i, line in enumerate(calls)
                                    if line.startswith("python -u scripts/ci_go_test.py --check-modules default"))
                    self.assertEqual(calls[:reporter].count(command), 7)

    def test_independent_matrix_checks(self):
        for failure in ("go test -mod=readonly -json -count=1 -timeout=20m", f"go build -o {self.tmp}"):
            with self.subTest(failure=failure):
                run = self.invoke(failure)
                self.assertNotEqual(run.returncode, 0)
                self.assertIn("  - Build matrix", run.stdout)
                calls = self.calls.read_text(encoding="utf-8").splitlines()
                self.assertEqual(sum("/build-matrix/" in cmd for cmd in calls), 8)
        text = (self.root / ".github/workflows/main.yml").read_text()
        job = text.split("  build-matrix:\n", 1)[1]
        self.assertIn("id: setup", job)
        self.assertIn("    timeout-minutes: 45\n", job.split("    steps:", 1)[0])
        self.assertIn("fail-fast: false", job)
        independent = "if: ${{ !cancelled() && steps.setup.outcome == 'success' }}\n"
        self.assertIn(independent + "        run: |\n          cd cmd/btcctl", job)
        self.assertIn(independent + "        shell: bash\n"
                      "        run: bash scripts/check_native_storage.sh", job)

    def test_group_failures_survive_later_success(self):
        for command, group in (
            ("make unit-cover", "Unit coverage"),
            ("python3 scripts/ci_coverage.py", "Unit coverage"),
            ("make unit-race", "Unit race"),
            ("make check-btcutil", "Local Go modules"),
            ("make check-go-workspace", "Local Go modules"),
            ("make check-local-rpctest", "Local Go modules"),
            ("make check-release-upgrade", "Packaged node upgrade and rollback"),
            ("make check-chain-recovery", "Chain recovery"),
            ("make check-expiry-benchmarks", "Chain recovery"),
            ("make check-storage-prune", "Experimental storage"),
            ("make check-test-snapshot", "Chain recovery"),
            ("make check-shared-utxo", "Chain recovery"),
            ("python3 -u scripts/ci_go_test.py --check-modules cover", "Unit coverage"),
            ("python3 -u scripts/ci_go_test.py --check-modules race", "Unit race"),
            ("python3 -u scripts/ci_go_test.py --require TestFullBlocks", "Chain recovery"),
            ("make unit-rpctest", "RPC integration (rpctest)"),
            ("go test -mod=readonly -json -count=1 ./chaincfg ./wire", "OBTC smoke"),
            ("python3 -u scripts/ci_go_test.py --check-packages ./chaincfg ./wire", "OBTC smoke"),
            ("go build -o btcd .", "RPC integration (rpctest)"),
            ("make unit-rpctest-race", "RPC integration (rpctest)"),
            ("go vet", "Code quality"),
            ("gofmt", "Code quality"),
        ):
            with self.subTest(command=command):
                run = self.invoke(command)
                self.assertIn("fixture failure", run.stdout)
                self.assertNotEqual(run.returncode, 0, command)
                self.assertIn(f"  - {group}", run.stdout)
                self.assertIn("Build matrix passed", run.stdout)
                self.assertNotIn("All selected local workflow simulations passed", run.stdout)


    def test_independent_recovery_and_tool_checks(self):
        for command, expected in (
            ("make check-go-workspace", ("make check-local-rpctest",)),
            ("make check-chain-recovery", ("make check-expiry-benchmarks", "make check-test-snapshot",
                                           "make check-shared-utxo")),
            ("go test -mod=readonly -json -count=1 ./chaincfg ./wire",
             ("make check-doc-links", "make check-obtc-parameters", "make check-python-tests",
              "make check-operator-tests")),
            ("make check-doc-links", ("make check-python-tests", "make check-operator-tests")),
        ):
            with self.subTest(command=command):
                run = self.invoke(command)
                self.assertNotEqual(run.returncode, 0)
                self.assertIn("fixture failure", run.stdout)
                self.assertIn("Checking script entrypoints", run.stdout)
                calls = self.calls.read_text().splitlines()
                for check in expected:
                    self.assertIn(check, calls)

        workflow = (self.root / ".github/workflows/main.yml").read_text()
        for target in ("make check-expiry-benchmarks", "make check-test-snapshot", "make check-shared-utxo",
                       "make check-python-tests",
                       "make check-operator-tests", "bash scripts/check_script_entrypoints.sh"):
            self.assertIn("if: ${{ !cancelled() && steps.setup.outcome == 'success' }}\n"
                          "        run: " + target, workflow)

    def test_quality_checks_all_builds(self):
        default = "go vet -mod=readonly ./..."
        tagged = "go vet -mod=readonly -tags=rpctest ./..."
        for failure in (default, tagged):
            with self.subTest(failure=failure):
                run = self.invoke(failure)
                self.assertNotEqual(run.returncode, 0)
                self.assertIn("  - Code quality", run.stdout)
                calls = self.calls.read_text(encoding="utf-8").splitlines()
                self.assertEqual(calls.count(default), 7)
                self.assertEqual(calls.count(tagged), 7)
                self.assertIn("gofmt -s -l .", calls)
        workflow = (self.root / ".github/workflows/main.yml").read_text()
        job = workflow.split("  vet:\n", 1)[1].split("  build-matrix:", 1)[0]
        self.assertIn("id: setup", job)
        runner = "bash scripts/for_each_go_module.sh --keep-going "
        self.assertIn(runner + default, job)
        for command in (runner + tagged, "|\n          unformatted=$(gofmt"):
            self.assertIn("if: ${{ !cancelled() && steps.setup.outcome == 'success' }}\n"
                          "        run: " + command, job)

    def test_independent_rpc_suites(self):
        # A failed ordinary run must not hide an independent race failure.
        run = self.invoke("make unit-rpctest")
        self.assertNotEqual(run.returncode, 0)
        self.assertIn("  - RPC integration (rpctest)", run.stdout)
        calls = self.calls.read_text(encoding="utf-8").splitlines()
        self.assertIn("make unit-rpctest-race", calls)

        # Neither suite may rely on a stale node after a failed build.
        run = self.invoke("go build -o btcd .")
        self.assertNotEqual(run.returncode, 0)
        self.assertNotIn("make unit-rpctest", self.calls.read_text(encoding="utf-8"))

        workflow = (self.root / ".github/workflows/main.yml").read_text(encoding="utf-8")
        self.assertIn("id: harness\n        run: go build -o btcd .", workflow)
        self.assertIn("if: ${{ !cancelled() && steps.harness.outcome == 'success' }}\n"
                      "        run: make unit-rpctest-race", workflow)

    def test_existing_files_survive_success_and_failure(self):
        for fail in ("", "go test -mod=readonly -json -count=1 ./chaincfg ./wire", "make unit-cover"):
            with self.subTest(fail=fail):
                for name in ("validate_obtc_local.go", "btcec/coverage.txt.bak"):
                    (self.root / name).write_bytes(b"keep this file")
                run = self.invoke(fail)
                self.assertEqual(run.returncode == 0, not fail, run.stdout)
                for name in ("validate_obtc_local.go", "btcec/coverage.txt.bak"):
                    path = self.root / name
                    self.assertTrue(path.exists(), name)
                    self.assertEqual(path.read_bytes(), b"keep this file")
                self.assertEqual(list(self.tmp.iterdir()), [])

    def test_docker_only_leaves_go_inputs_alone(self):
        original = self.root / "validate_obtc_local.go"
        original.write_bytes(b"untouched")
        run = self.invoke("", "--docker-only")
        self.assertEqual(run.returncode, 0, run.stdout)
        self.assertTrue(original.exists())
        self.assertEqual(original.read_bytes(), b"untouched")
        calls = self.calls.read_text(encoding="utf-8")
        self.assertIn("docker buildx build ", calls)
        self.assertNotIn("make ", calls)
        self.assertNotIn("go run", calls)


    def test_syntax_is_checked_beyond_the_first_script(self):
        for name in ("validation/devnet_replay_audit.sh", "validation/run_tool.sh",
                     "phase6/collect_validation_snapshot.sh"):
            with self.subTest(script=name):
                path = self.scripts / name
                original = path.read_bytes()
                path.write_bytes(b"if then\n")
                run = self.invoke()
                path.write_bytes(original)
                self.assertNotEqual(run.returncode, 0)
                self.assertIn(name, run.stdout)
                self.assertIn("  - OBTC smoke", run.stdout)

    def test_syntax_discovers_nested_scripts_without_running_them(self):
        names = ["new tool/check with spaces.sh", "another/nested/test_example.sh"]
        sentinel = self.root / "ran-extra-script"
        for name in names:
            self.install(self.scripts / name, 'touch ran-extra-script\n')
        run = self.invoke()
        self.assertEqual(run.returncode, 0, run.stdout)
        self.assertFalse(sentinel.exists())
        for name in names:
            self.assertIn(f"Checking scripts/{name}", run.stdout)
            self.install(self.scripts / name, "if then\n")
        run = self.invoke()
        self.assertNotEqual(run.returncode, 0)
        for name in names:
            self.assertIn(f"Checking scripts/{name}", run.stdout)
        self.assertIn("  - OBTC smoke", run.stdout)

    def test_script_modes_are_not_rewritten(self):
        path = self.scripts / "validation/testnet_smoke.sh"
        path.chmod(0o600)
        run = self.invoke()
        self.assertNotEqual(run.returncode, 0)
        self.assertIn("  - OBTC smoke", run.stdout)
        self.assertFalse(os.access(path, os.X_OK))

    def test_help_checks_are_required(self):
        self.install(self.scripts / "validation/demo.sh", "#!/bin/bash\nexit 1\n")
        run = self.invoke()
        self.assertNotEqual(run.returncode, 0)
        self.assertIn("  - OBTC smoke", run.stdout)


    def test_docs_and_runner_checks_are_required(self):
        for target in ("check-doc-links", "check-obtc-parameters", "check-python-tests", "check-operator-tests"):
            with self.subTest(target=target):
                run = self.invoke(f"make {target}")
                self.assertIn("fixture failure", run.stdout)
                self.assertNotEqual(run.returncode, 0)
                self.assertIn("  - OBTC smoke", run.stdout)


    def test_quality_reaches_nested_modules(self):
        run = self.invoke(str(self.scripts / "validation"))
        self.assertIn("fixture failure at go", run.stdout)
        self.assertNotEqual(run.returncode, 0)
        self.assertIn("  - Code quality", run.stdout)


class GoTestReport(unittest.TestCase):
    def invoke(self, lines, *args, cwd=None):
        with tempfile.TemporaryDirectory() as temp:
            summary = Path(temp, "summary.md")
            summary.write_text("existing output\n", encoding="utf-8")
            result = subprocess.run(
                ["python3", str(ROOT / "scripts" / "ci_go_test.py"), *args],
                cwd=cwd,
                env=dict(os.environ, GITHUB_STEP_SUMMARY=str(summary), GOWORK="off"),
                input="".join(line + "\n" for line in lines), text=True,
                stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=90,
            )
            text = summary.read_text(encoding="utf-8")
            self.assertTrue(text.startswith("existing output\n"))
            return result, text

    @staticmethod
    def event(action, name=None, package="example"):
        data = {"Action": action, "Package": package}
        if name:
            data["Test"] = name
        return json.dumps(data)

    def completed(self, action, name=None, package="example"):
        """Keep paired events together when omitting whole test results."""
        start = self.event("run" if name else "start", name, package)
        return start + "\n" + self.event(action, name, package)

    def parent_run(self, name, *children, package="example"):
        return "\n".join([self.event("run", name, package), *children,
                          self.event("pass", name, package)])

    def package_run(self, *tests, package="example"):
        return "\n".join([self.event("start", package=package), *tests,
                          self.event("pass", package=package)])

    def test_packages_must_enclose_their_results(self):
        started = self.event("start")
        finished = self.event("pass")
        test = self.completed("pass", "TestA")
        for reason, lines in (
            ("test without package", [test]),
            ("different package", [self.package_run(test, package="other")]),
            ("late result", [started, finished, test]),
            ("skipped package", [started, test, self.event("skip")]),
            ("unnamed test", [self.event("run"), test, finished]),
            ("named package", [started, self.event("start", "TestA"), self.event("pass", "TestA"), finished]),
            ("missing package name", [self.package_run(self.completed("pass", "TestA", ""), package="")]),
        ):
            with self.subTest(reason=reason):
                run, summary = self.invoke(lines)
                self.assertNotEqual(run.returncode, 0, run.stdout)
                self.assertIn("Go test run failed", summary)
        run, _ = self.invoke([self.package_run(test)])
        self.assertEqual(run.returncode, 0, run.stdout)

    def test_compact_progress_and_failure_replay(self):
        def output(text):
            return json.dumps({"Action": "output", "Package": "example", "Output": text + "\n"})

        # Exceed the in-memory spool limit. A healthy run only needs the
        # seed, per-package result and verified test count in the console.
        lines = ["Go module .", self.event("start"), output("-test.shuffle 37"),
                 output("begin diagnostic"), output("x" * (1 << 20)), output("end diagnostic"),
                 self.completed("pass", "TestA")]
        complete = lines + [self.event("pass")]
        normal, summary = self.invoke(complete)
        compact, compact_summary = self.invoke(complete, "--compact")
        self.assertEqual(normal.returncode, 0)
        self.assertEqual(compact.returncode, 0)
        self.assertEqual(summary, compact_summary)
        self.assertIn("begin diagnostic", normal.stdout)
        self.assertNotIn("diagnostic", compact.stdout)
        self.assertIn("example -test.shuffle 37", compact.stdout)
        self.assertIn("pass example", compact.stdout)

        for reason, events, flags in (
            ("test", lines + [self.completed("fail", "TestB"), self.event("fail")], []),
            ("skip", lines + [self.completed("skip", "TestB"), self.event("pass")], []),
            ("missing", complete, ["--require", "TestB"]),
            ("truncated", lines, []),
        ):
            with self.subTest(reason=reason):
                result, summary = self.invoke(events, "--compact", *flags)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("Go test run failed", summary)
                self.assertEqual(result.stdout.count("begin diagnostic"), 1)
                self.assertEqual(result.stdout.count("end diagnostic"), 1)

    def test_module_progress_and_package_without_tests(self):
        lines = [
            "Go module .", self.completed("skip", package="empty"),
            self.package_run(self.parent_run("TestA", self.completed("pass", "TestA/case"))),
            "Go module nested",
            json.dumps({"Action": "output", "Output": "diagnostic\n"}),
            self.package_run(self.completed("pass", "TestB")),
        ]
        run, summary = self.invoke(lines, "--require", "TestA", "--require", "TestB")
        self.assertEqual(run.returncode, 0, run.stdout)
        self.assertIn("diagnostic", run.stdout)
        self.assertIn("Go module nested", run.stdout)
        self.assertIn("2 top-level", summary)
        self.assertIn("1 subtest", summary)
        self.assertIn("Skipped 0", summary)

    def test_required_subtest(self):
        requirement = ("--require", "TestRecovery", "--require", "TestRecovery/long")
        events = self.package_run(self.parent_run("TestRecovery", self.completed("pass", "TestRecovery/long")))
        run, summary = self.invoke([events], *requirement)
        self.assertEqual(run.returncode, 0, run.stdout)
        self.assertIn("1 top-level", summary)
        self.assertIn("1 subtest", summary)
        for action, name in (("pass", "short"), ("skip", "long"), ("run", "long"), ("fail", "long")):
            with self.subTest(action=action, name=name):
                part = "TestRecovery/" + name
                event = self.event("run", part) if action == "run" else self.completed(action, part)
                run, _ = self.invoke([self.package_run(self.parent_run("TestRecovery", event))], *requirement)
                self.assertNotEqual(run.returncode, 0, run.stdout)
                self.assertIn("TestRecovery/long", run.stdout)

    def test_damaged_record_does_not_hide_later_results(self):
        complete = self.package_run(self.completed("pass", "TestLater"))
        for line in ('{"Action":', '{}', '{"Action":"output","Output":null}',
                     '{"Action":"run","Test":42}', '{"Action":"start","Package":[]}',
                     '{"Action":"skip","Test":"TestMissingPackage"}',
                     '{"Action":"pass","Test":"TestMissingPackage"}',
                     '{"Action":"start","Package":""}', '{"Action":"fail"}'):
            with self.subTest(line=line):
                run, summary = self.invoke(["Go module .", line, complete])
                self.assertNotEqual(run.returncode, 0)
                self.assertNotIn("Traceback", run.stdout)
                self.assertIn("Invalid Go test event on line 2", run.stdout)
                self.assertIn("Passed 1 top-level", summary)
                self.assertIn("Go test run failed", summary)

    def test_indented_events_preserve_failures_and_later_results(self):
        normal = self.package_run(self.completed("pass", "TestLater"))
        indented = ["  " + line for line in normal.splitlines()]
        run, _ = self.invoke(indented, "--require", "TestLater")
        self.assertEqual(run.returncode, 0, run.stdout)
        for event in (self.event("build-fail"), '{"Action":"fail"', '{}'):
            with self.subTest(event=event):
                run, summary = self.invoke(["  " + event, normal], "--compact")
                self.assertNotEqual(run.returncode, 0)
                self.assertIn("Passed 1 top-level", summary)
                self.assertIn("Go test run failed", summary)

    def test_incomplete_or_failed_runs(self):
        passed = self.completed("pass", "TestA")
        complete = self.package_run(passed)
        for reason, lines in (
            ("no output", []),
            ("no tests matched", [self.completed("pass")]),
            ("no tests in a module", ["Go module one", complete, "Go module two"]),
            ("test skipped", [self.package_run(passed, self.completed("skip", "TestB"))]),
            ("subtest skipped", [self.package_run(self.parent_run("TestA", self.completed("skip", "TestA/part")))]),
            ("test failed", [self.package_run(self.completed("fail", "TestB"), passed)]),
            ("package failed", [self.event("start"), passed, self.event("fail")]),
            ("build failed", [self.event("build-fail"), complete]),
            ("incomplete json", [complete, '{"Action":']),
            ("missing package result", [self.event("start"), passed]),
            ("missing test result", [self.package_run(self.event("run", "TestB"), passed)]),
            ("missing subtest result", [self.package_run(self.parent_run("TestA", self.event("run", "TestA/part")))]),
            ("repeated module", ["Go module .", complete, "Go module .", complete]),
            ("other module's unfinished package", [
                "Go module .", self.event("start"), passed, "Go module child", complete,
            ]),
        ):
            with self.subTest(reason=reason):
                run, _ = self.invoke(lines)
                self.assertNotEqual(run.returncode, 0, run.stdout)

        run, _ = self.invoke([complete], "--require", "TestB")
        self.assertNotEqual(run.returncode, 0)
        self.assertIn("Missing required tests TestB", run.stdout)

    def test_results_need_matching_starts(self):
        events = [
            self.event("start"), self.event("run", "TestA"),
            self.event("run", "TestA/long"), self.event("pass", "TestA/long"),
            self.event("pass", "TestA"), self.event("pass"),
        ]
        for i in range(3):
            with self.subTest(missing=events[i]):
                run, summary = self.invoke(events[:i] + events[i+1:])
                self.assertNotEqual(run.returncode, 0, run.stdout)
                self.assertIn("Result without start", run.stdout)
                self.assertIn("Go test run failed", summary)
        for i in range(3, 6):
            with self.subTest(duplicate=events[i]):
                run, _ = self.invoke(events[:i+1] + events[i:])
                self.assertNotEqual(run.returncode, 0, run.stdout)
                self.assertIn("Result without start", run.stdout)

    def test_overlapping_starts_cannot_hide_a_missing_result(self):
        events = [
            self.event("start"), self.event("run", "TestA"),
            self.event("run", "TestA/long"), self.event("pass", "TestA/long"),
            self.event("pass", "TestA"), self.event("pass"),
        ]
        for i in range(3):
            with self.subTest(start=events[i]):
                run, _ = self.invoke(events[:i+1] + events[i:])
                self.assertNotEqual(run.returncode, 0, run.stdout)
                self.assertIn("Repeated start", run.stdout)
        # A parallel test can pause and continue without starting twice.
        parallel = events[:3] + [
            self.event("pause", "TestA/long"), self.event("cont", "TestA/long"),
        ] + events[3:]
        run, _ = self.invoke(parallel)
        self.assertEqual(run.returncode, 0, run.stdout)

    def test_required_subtest_matches_its_parent_run(self):
        parent = self.completed("pass", "TestRecovery", "store")
        part = self.completed("pass", "TestRecovery/cache/flush", "store")
        # A single t.Run can include slashes in its name.
        options = ("--require", "TestRecovery/cache/flush")
        run, _ = self.invoke([self.package_run(self.parent_run("TestRecovery", part, package="store"), package="store")], *options)
        self.assertEqual(run.returncode, 0, run.stdout)
        for lines in (
            [self.package_run(parent, package="store"),
             self.package_run(self.completed("pass", "TestRecovery/cache/flush", "other"), package="other")],
            [self.package_run(parent, package="store"), "Go module child",
             self.package_run(self.completed("pass", "TestB", "store"), part, package="store")],
            [self.package_run(parent, self.completed("pass", "TestRecovery#01/cache/flush", "store"),
                              package="store")],
        ):
            with self.subTest(lines=lines):
                run, summary = self.invoke(lines, *options)
                self.assertNotEqual(run.returncode, 0, run.stdout)
                self.assertIn("Subtest outside parent run", run.stdout)
                self.assertIn("Go test run failed", summary)

    def test_subtest_needs_live_parent(self):
        begin = self.event("run", "TestA")
        end = self.event("pass", "TestA")
        child = self.completed("pass", "TestA/long")
        for reason, events in (
            ("early", [self.package_run(child, begin, end)]),
            ("late", [self.package_run(begin, end, child)]),
            ("new run", [self.package_run(begin, end), self.package_run(child)]),
            ("crossed finish", [self.package_run(begin, self.event("run", "TestA/long"),
                                                  end, self.event("pass", "TestA/long"))]),
            ("reopened package", [self.package_run(begin), self.package_run(child, end)]),
        ):
            with self.subTest(reason=reason):
                run, summary = self.invoke(events, "--require", "TestA/long")
                self.assertNotEqual(run.returncode, 0, run.stdout)
                self.assertIn("Go test run failed", summary)

    def test_running_tests_with_the_same_name_in_two_packages(self):
        events = []
        for action, name in (("start", None), ("run", "TestA"),
                             ("pass", "TestA"), ("pass", None)):
            for package in ("a", "b"):
                events.append(self.event(action, name, package))
        run, _ = self.invoke(events)
        self.assertEqual(run.returncode, 0, run.stdout)
        for missing in (4, 5, 6, 7):
            with self.subTest(missing=missing):
                run, _ = self.invoke(events[:missing] + events[missing+1:])
                self.assertNotEqual(run.returncode, 0, run.stdout)

    def test_top_level_inventory(self):
        with tempfile.TemporaryDirectory(prefix="test inventory ") as temp:
            root = Path(temp)
            (root / "go.mod").write_text("module sample\n\ngo 1.24.0\n")
            (root / "first_test.go").write_text("""package sample
import (
    "fmt"
    "testing"
)
func TestA(t *testing.T) {}
func TestB(t *testing.T) {}
func FuzzC(f *testing.F) { f.Fuzz(func(t *testing.T, input string) {}) }
func Example() {
    fmt.Println("ok")
    // Output: ok
}
func Example_illustration() {}
func BenchmarkSpeed(b *testing.B) {}
""")
            nested = root / "extra"
            nested.mkdir()
            (nested / "go.mod").write_text("module extra\n\ngo 1.24.0\n")
            (nested / "other_test.go").write_text("""package extra_test
import "testing"
func TestB(t *testing.T) {}
""")
            # An unrelated module in testdata is a fixture.
            fixture = root / "testdata" / "tool"
            fixture.mkdir(parents=True)
            (fixture / "go.mod").write_text("module fixture\n")
            lines = ["Go module .", self.event("start", package="sample"),
                     self.parent_run("TestA", self.completed("pass", "TestA/part", "sample"), package="sample")]
            lines.extend(self.completed("pass", name, "sample") for name in ("TestB", "FuzzC", "Example"))
            lines.append(self.event("pass", package="sample"))
            extra = ["Go module extra", self.package_run(self.completed("pass", "TestB", "extra"), package="extra")]
            run, summary = self.invoke(lines + extra, "--check-modules", "default", cwd=temp)
            self.assertEqual(run.returncode, 0, run.stdout)
            self.assertIn("Verified 5 top-level tests", summary)
            run, _ = self.invoke(lines, "--check-modules", "default", cwd=temp)
            self.assertNotEqual(run.returncode, 0)
            self.assertIn("extra", run.stdout)
            options = ("--check-modules", "cover")
            run, summary = self.invoke(lines + extra, *options, cwd=temp)
            self.assertEqual(run.returncode, 0, run.stdout)
            self.assertIn("Verified 5 top-level tests", summary)
            for name in ("TestA", "TestA#01", "TestUnlisted"):
                with self.subTest(unexpected=name):
                    events = lines[:-1] + [self.completed("pass", name, "sample"), lines[-1]] + extra
                    run, summary = self.invoke(events, *options, cwd=temp)
                    self.assertNotEqual(run.returncode, 0)
                    self.assertIn("Unexpected or repeated result", run.stdout)
                    self.assertNotIn("Verified", summary)
            for name in ("TestB", "FuzzC", "Example"):
                partial = [line for line in lines if line != self.completed("pass", name, "sample")]
                run, _ = self.invoke(partial + extra, *options, cwd=temp)
                self.assertNotEqual(run.returncode, 0, run.stdout)
                self.assertIn(f"sample.{name}", run.stdout)
            swapped = [*lines[:-2], lines[-1], extra[1], extra[0], self.package_run(lines[-2], package="sample")]
            run, _ = self.invoke(swapped, *options, cwd=temp)
            self.assertNotEqual(run.returncode, 0, run.stdout)
            self.assertIn("extra.TestB", run.stdout)
            run, _ = self.invoke(lines, *options, cwd=temp)
            self.assertNotEqual(run.returncode, 0, run.stdout)
            self.assertIn("extra", run.stdout)

    def test_inventory_errors_retain_job_summary(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / "go.mod").write_text("module sample\n\ngo 1.24.0\n")
            (root / "a_test.go").write_text(
                'package sample\nimport "testing"\nfunc TestA(t *testing.T) {}\n'
            )
            later = root / "later"
            later.mkdir()
            (later / "go.mod").write_text("module later\n\ngo 1.24.0\n")
            (later / "b_test.go").write_text(
                'package later\nimport "testing"\nfunc TestB(t *testing.T) {}\n'
            )
            lines = ["Go module .", self.package_run(
                self.completed("pass", "TestA", "sample"), package="sample"
            )]
            options = ("--check-modules", "default")
            run, summary = self.invoke(lines, *options, cwd=temp)
            self.assertNotEqual(run.returncode, 0)
            self.assertIn("Go module mismatch", run.stdout)
            self.assertIn("Passed 1 top-level", summary)
            self.assertIn("Go test run failed", summary)

            (root / "a_test.go").write_text("package sample\nfunc TestA(\n")
            run, summary = self.invoke(lines + ["Go module later"], *options, cwd=temp)
            self.assertNotEqual(run.returncode, 0)
            self.assertNotIn("Traceback", run.stdout)
            self.assertIn("Cannot list tests in module .", run.stdout)
            self.assertIn("Missing test result for later.TestB", run.stdout)
            self.assertIn("Passed 1 top-level", summary)
            self.assertIn("Go test run failed", summary)

    def test_inventory_includes_packages_without_tests(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / "go.mod").write_text("module sample\n\ngo 1.24.0\n")
            (root / "main_test.go").write_text(
                'package sample\nimport "testing"\nfunc TestA(t *testing.T) {}\n'
            )
            (root / "helper").mkdir()
            (root / "helper" / "doc.go").write_text("package helper\n")
            run = self.package_run(self.completed("pass", "TestA", "sample"), package="sample")
            helper = self.completed("skip", package="sample/helper")
            options = ("--check-modules", "default")
            result, summary = self.invoke(["Go module .", run, helper], *options, cwd=temp)
            self.assertEqual(result.returncode, 0, result.stdout)
            self.assertIn("Verified 1 top-level tests", summary)
            for reason, changes in (
                ("omitted", []),
                ("duplicate", [helper, helper]),
                ("unexpected", [helper, self.completed("skip", package="sample/other")]),
            ):
                with self.subTest(reason=reason):
                    result, summary = self.invoke(["Go module .", run, *changes], *options, cwd=temp)
                    self.assertNotEqual(result.returncode, 0, result.stdout)
                    self.assertIn("package result for sample/", result.stdout)
                    self.assertIn("Go test run failed", summary)

    def test_native_package_inventory(self):
        with tempfile.TemporaryDirectory(prefix="native tests ") as temp:
            root = Path(temp)
            (root / "go.mod").write_text("module sample\n\ngo 1.24.0\n")
            for package in ("store", "store/data", "sync", "other"):
                base = root / package
                base.mkdir()
                (base / "test_test.go").write_text(
                    'package example\nimport "testing"\nfunc TestRead(t *testing.T) {}\n'
                )
            options = ("--check-packages", "./store/...", "./sync", "--require", "TestRead")
            events = [self.package_run(self.completed("pass", "TestRead", pkg), package=pkg)
                      for pkg in ("sample/store", "sample/store/data", "sample/sync")]
            run, summary = self.invoke(events, *options, cwd=temp)
            self.assertEqual(run.returncode, 0, run.stdout)
            self.assertIn("Verified 3 top-level tests", summary)
            for partial in (events[1:], events + events[:1],
                            events + [self.package_run(self.completed("pass", "TestRead", "sample/other"),
                                                       package="sample/other")]):
                run, summary = self.invoke(partial, *options, cwd=temp)
                self.assertNotEqual(run.returncode, 0, run.stdout)
                self.assertNotIn("Verified", summary)
            (root / "empty").mkdir()
            (root / "empty" / "doc.go").write_text("package empty\n")
            run, _ = self.invoke(events, "--check-packages", "./empty", cwd=temp)
            self.assertNotEqual(run.returncode, 0, run.stdout)
            self.assertIn("No tests listed for", run.stdout)

    def test_matching_internal_and_external_test_names(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / "go.mod").write_text("module sample\n\ngo 1.24.0\n")
            for package in ("sample", "sample_test"):
                (root / f"{package}_test.go").write_text(
                    f'package {package}\nimport "testing"\nfunc TestA(t *testing.T) {{}}\n'
                )
            events = subprocess.check_output(
                ["go", "test", "-cover", "-json", "./..."], cwd=temp, text=True,
                env=dict(os.environ, GOWORK="off"), timeout=90,
            )
            run, summary = self.invoke(["Go module .", *events.splitlines()],
                                       "--check-modules", "cover", cwd=temp)
            self.assertEqual(run.returncode, 0, run.stdout)
            self.assertIn("Verified 2 top-level tests", summary)

    def test_terminal_results_and_failed_summary(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / "go.mod").write_text("module sample\n\ngo 1.24.0\n")
            (root / "sample_test.go").write_text(
                'package sample\nimport "testing"\nfunc TestA(t *testing.T) {}\n'
            )
            options = ("--check-packages", ".", "--require", "TestA")
            passed = self.completed("pass", "TestA", "sample")
            for name, events in (
                ("failed", [self.package_run(self.completed("fail", "TestA", "sample"), package="sample")]),
                ("skipped", [self.package_run(self.completed("skip", "TestA", "sample"), package="sample")]),
                ("subtest", [self.package_run(self.parent_run(
                    "TestA", self.completed("skip", "TestA/part", "sample"), package="sample"), package="sample")]),
                ("package", [self.event("start", package="sample"), passed,
                             self.event("fail", package="sample")]),
                ("unfinished", [self.event("start", package="sample"), passed]),
            ):
                with self.subTest(name=name):
                    run, summary = self.invoke(events, *options, cwd=temp)
                    self.assertNotEqual(run.returncode, 0)
                    self.assertNotIn("Missing test result", run.stdout)
                    self.assertNotIn("Missing required tests", run.stdout)
                    self.assertNotIn("Verified", summary)
                    self.assertIn("Go test run failed", summary)
                    if name == "failed":
                        self.assertIn("Failed sample.TestA", run.stdout)

    def test_tagged_discovery_failure_keeps_later_modules(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / "go.mod").write_text("module broken\ninvalid directive\n")
            child = root / "child"
            child.mkdir()
            (child / "go.mod").write_text("module nested\n\ngo 1.24.0\n")
            (child / "only_test.go").write_text(
                '//go:build rpctest\n\npackage nested\nimport "testing"\n'
                'func TestNode(t *testing.T) {}\n'
            )
            run, _ = self.invoke([], "--run-tag", "rpctest", cwd=temp)
            self.assertNotEqual(run.returncode, 0)
            self.assertIn("Go module child", run.stdout)
            self.assertNotIn("Traceback", run.stdout)
            report, summary = self.invoke(run.stdout.splitlines(), "--check-tag", "rpctest", cwd=temp)
            self.assertNotEqual(report.returncode, 0)
            self.assertIn("Cannot discover rpctest tests in module .", report.stdout)
            self.assertNotIn("Unexpected or repeated", report.stdout)
            self.assertIn("Passed 1 top-level", summary)
            self.assertIn("Go test run failed", summary)

    def test_tagged_module_inventory(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / "go.mod").write_text("module sample\n\ngo 1.24.0\n")
            for name, tag in (("Always", ""), ("Shared", "//go:build obtcshared\n\n")):
                (root / (name.lower() + "_test.go")).write_text(
                    tag + 'package sample\nimport "testing"\n'
                    f'func Test{name}(t *testing.T) {{}}\n'
                )
            flags = ("--check-modules", "default", "--module-tags", "obtcshared")
            covered = self.completed("pass", "TestAlways", "sample")
            missing = self.completed("pass", "TestShared", "sample")
            for tests, code in (((covered,), 1), ((covered, missing), 0)):
                events = ["Go module .", self.package_run(*tests, package="sample")]
                run, _ = self.invoke(events, *flags, cwd=temp)
                self.assertEqual(run.returncode, code, run.stdout)
                if code:
                    self.assertIn("Missing test result for sample.TestShared", run.stdout)
            bad, _ = self.invoke([], "--module-tags", "obtcshared", cwd=temp)
            self.assertNotEqual(bad.returncode, 0)
            self.assertIn("requires --check-modules", bad.stdout)

    def test_tagged_nested_module(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / "go.mod").write_text("module sample\n\ngo 1.24.0\n")
            child = root / "child"
            child.mkdir()
            (child / "go.mod").write_text("module nested\n\ngo 1.24.0\n")
            for path, package in ((root, "sample"), (child, "nested")):
                (path / "only_test.go").write_text(
                    f'//go:build rpctest\n\npackage {package}\nimport "testing"\n'
                    'func TestNode(t *testing.T) {}\n'
                )
            parent = self.package_run(self.completed("pass", "TestNode", "sample"), package="sample")
            nested = self.package_run(self.completed("pass", "TestNode", "nested"), package="nested")
            options = ("--check-tag", "rpctest")
            for events in ([parent], [parent, nested]):
                run, _ = self.invoke(events, *options, cwd=temp)
                self.assertNotEqual(run.returncode, 0)
                self.assertIn("nested.TestNode in module child", run.stdout)
            run, summary = self.invoke([parent, "Go module child", nested], *options, cwd=temp)
            self.assertEqual(run.returncode, 0, run.stdout)
            self.assertIn("Verified 2 top-level tests", summary)

            run, _ = self.invoke([parent, "Go module child", nested, nested], *options, cwd=temp)
            self.assertNotEqual(run.returncode, 0)
            self.assertIn("nested.TestNode in module child", run.stdout)

            # Run the actual tagged binaries, including the nested one.
            events = subprocess.run(
                ["python3", str(ROOT / "scripts" / "ci_go_test.py"), "--run-tag", "rpctest"],
                cwd=temp, env=dict(os.environ, GOWORK="off"), text=True,
                stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=90,
            )
            self.assertEqual(events.returncode, 0, events.stderr)
            self.assertIn("Go module child", events.stdout)
            run, summary = self.invoke(events.stdout.splitlines(), *options, cwd=temp)
            self.assertEqual(run.returncode, 0, run.stdout)
            self.assertIn("Verified 2 top-level tests", summary)
            # A failed module must make the run fail without hiding the
            # results from a later, independent module.
            case = root / "only_test.go"
            case.write_text(case.read_text().replace("t *testing.T) {}", "t *testing.T) { t.Fail() }"))
            failed = subprocess.run(
                ["python3", str(ROOT / "scripts" / "ci_go_test.py"), "--run-tag", "rpctest"],
                cwd=temp, env=dict(os.environ, GOWORK="off"), text=True,
                stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=90,
            )
            self.assertNotEqual(failed.returncode, 0)
            self.assertIn("Go module child", failed.stdout)
            run, summary = self.invoke(failed.stdout.splitlines(), *options, cwd=temp)
            self.assertNotEqual(run.returncode, 0)
            self.assertIn("Failed sample.TestNode", run.stdout)
            self.assertNotIn("Missing test result", run.stdout)
            self.assertIn("Passed 1 top-level", summary)
            run, _ = self.invoke([], "--run-tag", "absent", cwd=temp)
            self.assertNotEqual(run.returncode, 0)
            self.assertIn("No test packages", run.stdout)

    def test_tagged_package_coverage(self):
        # Ask the Go tool to select files. Include an external test package,
        # an entirely tagged package and tests for a different build tag.
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / "go.mod").write_text("module example\n\ngo 1.24.0\n")
            for directory, package, tag in [
                ("a", "a", ""), ("a", "a_test", "rpctest"),
                ("b", "b", "rpctest"), ("c", "c", "other"),
                ("d", "d", "!rpctest"), ("e", "e", ""),
            ]:
                path = root / directory / (package + "_case_test.go")
                path.parent.mkdir(exist_ok=True)
                constraint = f"//go:build {tag}\n\n" if tag else ""
                test_name = "TestRead" if tag else "TestDefault"
                path.write_text(constraint + f'package {package}\nimport "testing"\n'
                                f'func {test_name}(t *testing.T) {{}}\n')
            default = self.completed("pass", "TestDefault", "example/a")
            tagged = self.completed("pass", "TestRead", "example/a")
            passed = [self.package_run(default, tagged, package="example/a"),
                      self.package_run(self.completed("pass", "TestRead", "example/b"), package="example/b")]
            options = ("--check-tag", "rpctest")
            run, _ = self.invoke(passed, *options, cwd=temp)
            self.assertEqual(run.returncode, 0, run.stdout)
            for extra in ([], [self.completed("pass", package="example/b")],
                          [self.completed("pass", "TestRead/sub", "example/b")]):
                run, _ = self.invoke(passed[:1] + extra, *options, cwd=temp)
                self.assertNotEqual(run.returncode, 0, run.stdout)
                self.assertIn("example/b", run.stdout)
            # Running a default test in a tagged package cannot substitute
            # for the additional test selected by that tag.
            run, _ = self.invoke([self.package_run(default, package="example/a"), passed[1]], *options, cwd=temp)
            self.assertNotEqual(run.returncode, 0, run.stdout)
            self.assertIn("example/a.TestRead", run.stdout)
            run, _ = self.invoke(passed, "--check-tag", "absent", cwd=temp)
            self.assertNotEqual(run.returncode, 0, run.stdout)
            self.assertIn("No test packages", run.stdout)


if __name__ == "__main__":
    unittest.main()
