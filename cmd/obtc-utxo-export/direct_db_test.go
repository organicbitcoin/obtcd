// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestPreviewNetworkStart(t *testing.T) {
	for _, tc := range []struct {
		network string
		anchor  int32
		want    int32
	}{
		{"obtcmainnet", chaincfg.ObtcMainNetForkHeight, chaincfg.ObtcMainNetActivationHeight},
		{"obtcmainnet72h", chaincfg.ObtcMainNet72hForkHeight, chaincfg.ObtcMainNet72hActivationHeight},
		{"obtctestnet", 0, 120},
		{"obtcregtest", 100, 112},
	} {
		for _, agg := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/aggregate=%t", tc.network, agg), func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "input.gz")
				writeTestRows(t, path, utxoRow{SnapshotHeight: tc.anchor, SnapshotHash: "tag", TxID: "01", ExpiryHeight: 1, AmountSat: 1000})
				cfg := offlineConfig(t, path, "--network="+tc.network, fmt.Sprintf("--fork-height=%d", tc.anchor))
				cfg.AggregatePreview = agg
				if err := run(cfg); err != nil {
					t.Fatal(err)
				}
				var start, first uint64
				if agg {
					_, report := aggregatePreviewPaths(dir, tc.anchor, "tag")
					var a reapAggregateSummary
					readReport(t, report, &a)
					start, first = a.ReapStartHeight, a.FirstReapHeight
				} else {
					_, report := previewPaths(dir, tc.anchor, "tag")
					var d reapPreviewSummary
					readReport(t, report, &d)
					start, first = d.ReapStartHeight, d.ByHeight[0].ReapHeight
				}
				if start != uint64(tc.want) || first != uint64(tc.want) {
					t.Errorf("start %d first %d, want %d", start, first, tc.want)
				}
			})
		}
	}
}

func TestDirectExportRowBounds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		height int32
		amount int64
		window uint64
	}{
		{"negative height", -1, 1, 144},
		{"future", 11, 1, 144},
		{"negative amount", 1, -1, 144},
		{"wrap", 1, 1, math.MaxUint64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := blockchain.UTXOSnapshotEntry{BlockHeight: tc.height, Amount: tc.amount}
			if _, _, _, err := rowFromDirectUTXO(entry, 10, "tag", tc.window, 100, 0, 200); err == nil {
				t.Error("accepted invalid stored UTXO")
			}
		})
	}
}

// Create a disposable, normally validated legacy regtest database. The last
// block can be left in the cache to exercise the stale-state check.
func exportDatabase(t *testing.T, count int, flush bool) (string, []chainhash.Hash) {
	t.Helper()
	params := &chaincfg.RegressionNetParams
	path := filepath.Join(t.TempDir(), "blocks_ffldb")
	db, err := database.Create("ffldb", path, params.Net)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	chain, err := blockchain.New(&blockchain.Config{DB: db, ChainParams: params, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 16 << 20})
	if err != nil {
		t.Fatal(err)
	}
	hashes := []chainhash.Hash{*params.GenesisHash}
	for height := 1; height <= count; height++ {
		coinbase := wire.NewMsgTx(1)
		coinbase.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: math.MaxUint32}, []byte{2, byte(height), byte(height >> 8)}, nil))
		coinbase.AddTxOut(wire.NewTxOut(int64(height), []byte{txscript.OP_TRUE}))
		header := wire.BlockHeader{Version: 4, PrevBlock: hashes[height-1], MerkleRoot: coinbase.TxHash(),
			Bits: params.PowLimitBits, Timestamp: params.GenesisBlock.Header.Timestamp.Add(time.Duration(height) * 10 * time.Minute)}
		for {
			hash := header.BlockHash()
			if blockchain.HashToBig(&hash).Cmp(blockchain.CompactToBig(header.Bits)) <= 0 {
				break
			}
			header.Nonce++
		}
		msg := wire.NewMsgBlock(&header)
		if err := msg.AddTransaction(coinbase); err != nil {
			t.Fatal(err)
		}
		main, orphan, err := chain.ProcessBlock(btcutil.NewBlock(msg), blockchain.BFNone)
		if err != nil || !main || orphan {
			t.Fatalf("height %d: main=%v orphan=%v err=%v", height, main, orphan, err)
		}
		hashes = append(hashes, header.BlockHash())
	}
	if flush {
		if err := chain.FlushUtxoCache(blockchain.FlushRequired); err != nil {
			t.Fatal(err)
		}
	}
	if err := verifyForkAnchor(db, 0, nil); err == nil {
		t.Error("accepted nil anchor")
	}
	return path, hashes
}

func dbConfig(t *testing.T, path string, hashes []chainhash.Hash, options ...string) *config {
	t.Helper()
	height := len(hashes) - 1
	args := []string{"--network=obtcregtest", "--source=direct-db", "--dbnet=regtest", "--dbpath=" + path,
		fmt.Sprintf("--fork-height=%d", height), "--fork-hash=" + hashes[height].String(), "--outdir=" + t.TempDir()}
	cfg, err := parseConfig(append(args, options...))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestDirectExportDatabase(t *testing.T) {
	path, hashes := exportDatabase(t, 103, true)
	for _, tc := range []struct {
		name  string
		flags []string
		want  int64
		sum   int64
	}{
		{"all", nil, 3, 6},
		{"subset", []string{"--start-height=146", "--end-height=146"}, 1, 2},
		{"empty", []string{"--end-height=144"}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := dbConfig(t, path, hashes, tc.flags...)
			if err := run(cfg); err != nil {
				t.Fatal(err)
			}
			var manifest exportManifest
			readReport(t, manifestPathFor(cfg.OutDir, 103, cfg.ForkHash), &manifest)
			if manifest.Source != "btcd-db" || manifest.RowCount != tc.want || manifest.SumAmountSat != tc.sum ||
				manifest.SkippedImmatureCoinbaseCount != 100 || manifest.UTXOStateHash != cfg.ForkHash ||
				!manifest.UTXOStateConsistent || !manifest.SnapshotStable || manifest.StatsTotalUTXOs != -1 {
				t.Errorf("wrong manifest %+v", manifest)
			}
			raw := checkGzipHashes(t, manifest.OutputFile, manifest.SHA256, manifest.FileSHA256)
			dec := json.NewDecoder(bytes.NewReader(raw))
			for i := int64(0); i < tc.want; i++ {
				var row utxoRow
				if err := dec.Decode(&row); err != nil {
					t.Fatal(err)
				}
				if !row.IsCoinbase || row.SnapshotHash != cfg.ForkHash || row.AmountSat != int64(row.CreateHeight) ||
					row.ExpiryHeight != row.CreateHeight+144 || row.ScriptPubKeyLength != 1 ||
					row.ScriptPubKeySHA256Hex != fmt.Sprintf("%x", sha256.Sum256([]byte{txscript.OP_TRUE})) {
					t.Errorf("unexpected DB row %+v", row)
				}
			}
			_, summaryPath := aggregatePreviewPaths(cfg.OutDir, 103, cfg.ForkHash)
			var summary reapAggregateSummary
			readReport(t, summaryPath, &summary)
			if summary.SelectedInputs != tc.want || summary.TaxTotalSat+summary.RefundTotalSat != tc.sum || summary.ReapStartHeight != 115 {
				t.Errorf("wrong aggregate %+v", summary)
			}
			if err := run(cfg); err != nil {
				t.Fatalf("second export: %v", err)
			}
			if check := checkGzipHashes(t, manifest.OutputFile, manifest.SHA256, manifest.FileSHA256); !bytes.Equal(raw, check) {
				t.Error("unstable export")
			}
		})
	}

	for _, tc := range []struct {
		name  string
		flags []string
		want  string
	}{
		{"earlier", []string{"--fork-height=1", "--fork-hash=" + hashes[1].String()}, "best UTXO snapshot"},
		{"later", []string{"--fork-height=104"}, "read fork anchor"},
		{"mismatch", []string{"--fork-hash=" + hashes[1].String()}, "anchor mismatch"},
		{"bad hash", []string{"--fork-hash=x"}, "parse --fork-hash"},
		{"unknown dbnet", []string{"--dbnet=unknown"}, "unsupported --dbnet"},
		{"unknown backend", []string{"--dbtype=missing"}, "open missing"},
		{"past end", []string{"--start-height=248"}, "below start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := dbConfig(t, path, hashes, tc.flags...)
			if err := run(cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want %q", err, tc.want)
			}
			files, err := os.ReadDir(cfg.OutDir)
			if err != nil || len(files) != 0 {
				t.Errorf("unexpected files %v, %v", files, err)
			}
		})
	}
}

func TestDirectExportRequiresFlushedState(t *testing.T) {
	path, hashes := exportDatabase(t, 2, false)
	cfg := dbConfig(t, path, hashes, "--no-preview")
	if err := run(cfg); err == nil || !strings.Contains(err.Error(), "--allow-stale-utxo") {
		t.Fatalf("unflushed state: %v", err)
	}
	cfg.AllowStaleUTXO = true
	if err := run(cfg); err != nil {
		t.Fatal(err)
	}
	var m exportManifest
	readReport(t, manifestPathFor(cfg.OutDir, 2, cfg.ForkHash), &m)
	if m.UTXOStateConsistent || m.UTXOStateHash == cfg.ForkHash {
		t.Error("stale export reported as consistent")
	}
	if _, _, err := exportBTCDDB(cfg, &chaincfg.MainNetParams); err == nil {
		t.Fatal("expected missing expiry parameters")
	}
}

type exportCloseDB struct {
	database.DB
	failure error
	closes  int
}

func (db *exportCloseDB) Close() error {
	db.closes++
	return errors.Join(db.DB.Close(), db.failure)
}

func TestDirectExportCloseFailure(t *testing.T) {
	path, hashes := exportDatabase(t, 103, true)
	params := &chaincfg.ObtcRegTestParams
	for _, mode := range []string{"close", "anchor and close"} {
		t.Run(mode, func(t *testing.T) {
			cfg := dbConfig(t, path, hashes, "--no-preview")
			require.NoError(t, run(cfg))
			data := utxoPathFor(cfg.OutDir, 103, cfg.ForkHash)
			report := manifestPathFor(cfg.OutDir, 103, cfg.ForkHash)
			before, meta := readExportFile(t, data), readExportFile(t, report)
			// A filtered retry would replace the full export.
			cfg.StartHeight = 146
			if mode == "anchor and close" {
				cfg.ForkHash = hashes[1].String()
			}
			store, err := database.Open(cfg.DBType, path, chaincfg.RegressionNetParams.Net)
			require.NoError(t, err)
			db := &exportCloseDB{DB: store, failure: errors.New("source close failed")}
			name, m, err := exportOpenedDB(cfg, params, chaincfg.GetExpiryParams(params).WindowBlocks, db)
			require.Equal(t, 1, db.closes)
			require.ErrorIs(t, err, db.failure)
			if mode == "anchor and close" {
				require.ErrorContains(t, err, "anchor mismatch")
			}
			require.Empty(t, name)
			require.Nil(t, m)
			require.Equal(t, before, readExportFile(t, data))
			require.Equal(t, meta, readExportFile(t, report))
			entries, err := os.ReadDir(cfg.OutDir)
			require.NoError(t, err)
			require.Len(t, entries, 2)
			cfg.ForkHash = hashes[103].String()
			require.NoError(t, run(cfg))
		})
	}
}

func TestDirectExportInterruptedMigration(t *testing.T) {
	path, hashes := exportDatabase(t, 103, true)
	cfg := dbConfig(t, path, hashes, "--no-preview")
	require.NoError(t, run(cfg))
	data := utxoPathFor(cfg.OutDir, 103, cfg.ForkHash)
	report := manifestPathFor(cfg.OutDir, 103, cfg.ForkHash)
	before, manifest := readExportFile(t, data), readExportFile(t, report)
	setSource := func(version, height byte) {
		t.Helper()
		db, err := database.Open(cfg.DBType, path, chaincfg.RegressionNetParams.Net)
		require.NoError(t, err)
		require.NoError(t, db.Update(func(tx database.Tx) error {
			reverse := tx.Metadata().Bucket([]byte("hashidx"))
			if err := reverse.Put(hashes[103][:], []byte{height, 0, 0, 0}); err != nil {
				return err
			}
			return tx.Metadata().Put([]byte("utxosetversion"), []byte{version, 0, 0, 0})
		}))
		require.NoError(t, db.Close())
	}
	cfg.StartHeight = 146
	for _, state := range []struct{ version, height byte }{
		{1, 103}, {3, 103}, {2, 102},
	} {
		setSource(state.version, state.height)
		for _, allowStale := range []bool{false, true} {
			cfg.AllowStaleUTXO = allowStale
			require.Error(t, run(cfg))
			require.Equal(t, before, readExportFile(t, data))
			require.Equal(t, manifest, readExportFile(t, report))
			items, err := os.ReadDir(cfg.OutDir)
			require.NoError(t, err)
			require.Len(t, items, 2)
		}
	}
	setSource(2, 103)
	require.NoError(t, run(cfg))
	require.NotEqual(t, before, readExportFile(t, data))
}

func TestDirectExportTipCoins(t *testing.T) {
	path, hashes := exportDatabase(t, 103, true)
	cfg := dbConfig(t, path, hashes, "--no-preview")
	require.NoError(t, run(cfg))
	data := utxoPathFor(cfg.OutDir, 103, cfg.ForkHash)
	report := manifestPathFor(cfg.OutDir, 103, cfg.ForkHash)
	before, manifest := readExportFile(t, data), readExportFile(t, report)
	var key, saved []byte
	change := func(restore bool) {
		t.Helper()
		db, err := database.Open(cfg.DBType, path, chaincfg.RegressionNetParams.Net)
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		if !restore {
			require.NoError(t, blockchain.ForEachUTXOInDB(db, func(row blockchain.UTXOSnapshotEntry) error {
				if row.BlockHeight == 103 {
					require.Zero(t, row.OutPoint.Index)
					key = append(row.OutPoint.Hash[:], 0)
				}
				return nil
			}))
			require.NotEmpty(t, key)
		}
		require.NoError(t, db.Update(func(tx database.Tx) error {
			bucket := tx.Metadata().Bucket([]byte("utxosetv2"))
			if restore {
				return bucket.Put(key, saved)
			}
			saved = bytes.Clone(bucket.Get(key))
			require.NotEmpty(t, saved)
			return bucket.Delete(key)
		}))
	}
	// The missing tip output is immature and would not appear in
	// the export. Still refuse to label this snapshot consistent.
	change(false)
	cfg.StartHeight = 146
	for _, allow := range []bool{false, true} {
		cfg.AllowStaleUTXO = allow
		err := run(cfg)
		require.True(t, database.IsCorruption(err), "%v", err)
		require.ErrorContains(t, err, cfg.ForkHash)
		require.Equal(t, before, readExportFile(t, data))
		require.Equal(t, manifest, readExportFile(t, report))
	}
	change(true)
	require.NoError(t, run(cfg))
	require.NotEqual(t, before, readExportFile(t, data))
}
