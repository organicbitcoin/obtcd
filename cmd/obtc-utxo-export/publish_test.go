// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/cmd/internal/reapscan"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/stretchr/testify/require"
)

func TestExportManifestFailure(t *testing.T) {
	check := func(t *testing.T, cfg *config, height int32, hash string) {
		t.Helper()
		data := utxoPathFor(cfg.OutDir, height, hash)
		report := manifestPathFor(cfg.OutDir, height, hash)
		require.NoError(t, os.WriteFile(data, []byte("previous"), 0600))
		require.NoError(t, os.Mkdir(report, 0700))
		require.Error(t, run(cfg))
		require.Equal(t, []byte("previous"), readExportFile(t, data))
		entries, err := os.ReadDir(cfg.OutDir)
		require.NoError(t, err)
		require.Len(t, entries, 2)

		require.NoError(t, os.Remove(report))
		require.NoError(t, run(cfg))
		var m exportManifest
		readReport(t, report, &m)
		require.True(t, m.SnapshotStable)
		require.Equal(t, hash, m.SnapshotHash)
		checkGzipHashes(t, data, m.SHA256, m.FileSHA256)
	}
	t.Run("rpc", func(t *testing.T) {
		tip := testExportTip(7)
		steps := []exportReply{
			{"getblockchaininfo", "", tip},
			{"getexpiryindexstats", "", exportStats(1, 1)},
			{"listexpiring", "[0,151,2]", exportPage(0, 151, false, testExportRow(144, 1, 3))},
			{"getblockchaininfo", "", tip},
		}
		cfg := exportConfig(t, false, append(steps, steps...), "--no-preview")
		check(t, cfg, tip.Blocks, tip.BestBlockHash)
	})
	t.Run("direct", func(t *testing.T) {
		path, hashes := exportDatabase(t, 103, true)
		cfg := dbConfig(t, path, hashes, "--no-preview")
		check(t, cfg, 103, cfg.ForkHash)
	})
}

func TestPublishPairRollback(t *testing.T) {
	for _, step := range []string{"stage", "backup", "data", "report", "restore", "new data", "new report"} {
		t.Run(step, func(t *testing.T) {
			dir := t.TempDir()
			temp := filepath.Join(dir, "pending.gz")
			data := filepath.Join(dir, "stream.gz")
			report := filepath.Join(dir, "summary.json")
			havePrevious := step != "new data" && step != "new report"
			if havePrevious {
				require.NoError(t, os.WriteFile(data, []byte("old stream"), 0600))
				require.NoError(t, os.WriteFile(report, []byte("old report"), 0600))
			}
			require.NoError(t, os.WriteFile(temp, []byte("new stream"), 0600))
			var value any = "new report"
			if step == "stage" {
				value = func() {}
			}
			install, restore := errors.New("install"), errors.New("restore")
			var backup string
			rename := func(src, dst string) error {
				switch {
				case src == data:
					backup = dst
					if step == "backup" {
						return install
					}
				case src == temp && (step == "data" || step == "new data"):
					return install
				case dst == report:
					return install
				case src == backup && step == "restore":
					return restore
				}
				return os.Rename(src, dst)
			}
			err := publishPair(temp, data, report, value, rename)
			if step == "stage" {
				require.ErrorContains(t, err, "stage report")
				require.Empty(t, backup)
			} else {
				require.ErrorIs(t, err, install)
			}
			if !havePrevious {
				require.NoFileExists(t, data)
				require.NoFileExists(t, report)
			} else {
				require.Equal(t, "old report", string(readExportFile(t, report)))
				if step == "restore" {
					require.ErrorIs(t, err, restore)
					require.ErrorContains(t, err, backup)
					require.Equal(t, "old stream", string(readExportFile(t, backup)))
					require.Equal(t, "new stream", string(readExportFile(t, data)))
					return
				}
				require.Equal(t, "old stream", string(readExportFile(t, data)))
			}
			files, err := filepath.Glob(filepath.Join(dir, ".obtc-publish-*"))
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
}

func TestPreviewSummaryFailure(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	p := reap.DefaultREAPParamsForNet(params, reap.SortModeStrict)
	cfg := &config{Network: params.Name, PreviewShardSpan: 64}
	tip := testExportTip(7)
	for _, mode := range []string{"detail", "aggregate"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			data, report := filepath.Join(dir, "rows.gz"), filepath.Join(dir, "summary.json")
			require.NoError(t, os.WriteFile(data, []byte("previous"), 0600))
			require.NoError(t, os.Mkdir(report, 0700))
			publish := func() error {
				if mode == "detail" {
					return writePreviewFiles(nil, cfg.Network, params, tip.Blocks, tip.BestBlockHash, data, report, 10)
				}
				s := &reapscan.Snapshot{}
				s.Height, s.Hash = tip.Blocks, tip.BestBlockHash
				return writeAggregatePreviewFiles(s, cfg, p, data, report, 10)
			}
			require.Error(t, publish())
			require.Equal(t, []byte("previous"), readExportFile(t, data))
			require.NoError(t, os.Remove(report))
			require.NoError(t, publish())
			if mode == "detail" {
				var summary reapPreviewSummary
				readReport(t, report, &summary)
				checkGzipHashes(t, data, summary.DetailSHA256, summary.DetailFileSHA256)
			} else {
				var summary reapAggregateSummary
				readReport(t, report, &summary)
				checkGzipHashes(t, data, summary.BlocksSHA256, summary.BlocksFileSHA256)
			}
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, entries, 2)
		})
	}
}

func TestExportRowAmountBoundary(t *testing.T) {
	m := exportManifest{RowCount: 1, SumAmountSat: math.MaxInt64 - 1}
	before := m
	for _, amount := range []int64{-1, 2} {
		err := updateManifestForRow(&m, nil, utxoRow{AmountSat: amount}, true)
		require.ErrorContains(t, err, "export row 2")
		require.Equal(t, before, m)
	}
	require.NoError(t, updateManifestForRow(&m, nil, utxoRow{AmountSat: 1}, true))
	require.EqualValues(t, 2, m.RowCount)
	require.Equal(t, int64(math.MaxInt64), m.SumAmountSat)
}

func TestRPCExportWriteRetry(t *testing.T) {
	page := exportPage(0, 151, false, testExportRow(144, 1, 3))
	reply := exportReply{"listexpiring", "[0,151,2]", page}
	cfg := exportConfig(t, false, []exportReply{reply, reply})
	client, err := rpcClient(cfg)
	require.NoError(t, err)
	defer client.Shutdown()
	path := filepath.Join(cfg.OutDir, "snapshot.gz")
	require.NoError(t, os.WriteFile(path, []byte("previous"), 0600))
	start := exportManifest{SnapshotHeight: 7, EndHeight: 151, PageSize: 2}

	w, err := newJSONLGzipWriter(path)
	require.NoError(t, err)
	defer w.Abort()
	require.NoError(t, w.file.Close())
	first := start
	require.ErrorIs(t, scanExpiryPages(client, &first, w, 144), os.ErrClosed)
	w.Abort()
	checkPreviousSnapshot(t, path)

	retry, err := newJSONLGzipWriter(path)
	require.NoError(t, err)
	defer retry.Abort()
	m := start
	require.NoError(t, scanExpiryPages(client, &m, retry, 144))
	require.EqualValues(t, 1, m.RowCount)
	require.EqualValues(t, 1, m.ScannedExpiryKeys)
	require.EqualValues(t, 3, m.SumAmountSat)
	require.NoError(t, retry.Close())
	require.NotEmpty(t, checkGzipHashes(t, path, retry.SHA256(), retry.FileSHA256()))
}

func TestExportOutputFailure(t *testing.T) {
	closed, err := os.CreateTemp(t.TempDir(), "stdout")
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	for _, mode := range []string{"stable", "moving", "with preview", "detail", "aggregate"} {
		t.Run(mode, func(t *testing.T) {
			tip := testExportTip(7)
			if mode == "stable" || mode == "moving" || mode == "with preview" {
				end := tip
				if mode == "moving" {
					end = testExportTip(8)
				}
				script := []exportReply{
					{"getblockchaininfo", "", tip},
					{"getexpiryindexstats", "", exportStats(1, 1)},
					{"listexpiring", "[0,151,2]", exportPage(0, 151, false, testExportRow(144, 1, 3))},
					{"getblockchaininfo", "", end},
				}
				cfg := exportConfig(t, false, script)
				cfg.NoPreview = mode == "stable"
				err := runWithOutput(cfg, closed)
				require.ErrorIs(t, err, os.ErrClosed)
				require.ErrorContains(t, err, "report snapshot paths")
				if mode == "moving" {
					require.ErrorContains(t, err, "chain tip changed")
				}
				var m exportManifest
				readReport(t, manifestPathFor(cfg.OutDir, tip.Blocks, tip.BestBlockHash), &m)
				require.Equal(t, mode != "moving", m.SnapshotStable)
				checkGzipHashes(t, utxoPathFor(cfg.OutDir, tip.Blocks, tip.BestBlockHash), m.SHA256, m.FileSHA256)
				data, meta := previewPaths(cfg.OutDir, tip.Blocks, tip.BestBlockHash)
				if mode == "with preview" {
					require.ErrorContains(t, err, "report preview paths")
					var summary reapPreviewSummary
					readReport(t, meta, &summary)
					checkGzipHashes(t, data, summary.DetailSHA256, summary.DetailFileSHA256)
				} else {
					require.NoFileExists(t, data)
					require.NoFileExists(t, meta)
				}
				return
			}
			path := filepath.Join(t.TempDir(), "snapshot.gz")
			writeTestRows(t, path, utxoRow{SnapshotHeight: 7, SnapshotHash: tip.BestBlockHash, TxID: "01", ExpiryHeight: 144, AmountSat: 1500})
			cfg := offlineConfig(t, path)
			cfg.AggregatePreview = mode == "aggregate"
			require.ErrorIs(t, runWithOutput(cfg, closed), os.ErrClosed)
			if cfg.AggregatePreview {
				data, meta := aggregatePreviewPaths(cfg.OutDir, tip.Blocks, tip.BestBlockHash)
				var summary reapAggregateSummary
				readReport(t, meta, &summary)
				checkGzipHashes(t, data, summary.BlocksSHA256, summary.BlocksFileSHA256)
			} else {
				data, meta := previewPaths(cfg.OutDir, tip.Blocks, tip.BestBlockHash)
				var summary reapPreviewSummary
				readReport(t, meta, &summary)
				checkGzipHashes(t, data, summary.DetailSHA256, summary.DetailFileSHA256)
			}
		})
	}
}
