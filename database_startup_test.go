// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func startupDBPath(t *testing.T, network *params) {
	t.Helper()
	prevCfg, prevParams := cfg, activeNetParams
	t.Cleanup(func() { cfg, activeNetParams = prevCfg, prevParams })
	activeNetParams = network
	cfg = &config{DataDir: filepath.Join(t.TempDir(), netName(network)), DbType: "ffldb"}
}

func TestNodeDatabaseReuse(t *testing.T) {
	for _, tc := range []string{"absent", "empty", "unrelated"} {
		t.Run(tc, func(t *testing.T) {
			startupDBPath(t, &obtcMainNet72hParams)
			cfg.ObtcMainNet72h = true
			cfg.ReuseMainNetDB72h = true
			path := blockDbPath(cfg.DbType)
			require.Equal(t, filepath.Join(filepath.Dir(cfg.DataDir), netName(&mainNetParams), "blocks_ffldb"), path)
			require.Equal(t, wire.MainNet, blockDbNetwork())
			if tc != "absent" {
				require.NoError(t, os.MkdirAll(path, 0700))
			}
			if tc == "unrelated" {
				require.NoError(t, os.WriteFile(filepath.Join(path, "marker"), []byte("existing"), 0600))
			}
			db, err := loadBlockDB()
			if db != nil {
				require.NoError(t, db.Close())
				t.Error("empty mainnet path was initialized")
			}
			require.Error(t, err)
			require.NoDirExists(t, filepath.Join(path, "metadata"))
			require.NoDirExists(t, cfg.DataDir)
			if tc == "unrelated" {
				data, err := os.ReadFile(filepath.Join(path, "marker"))
				require.NoError(t, err)
				require.Equal(t, "existing", string(data))
			}
		})
	}
	t.Run("existing below anchor", func(t *testing.T) {
		startupDBPath(t, &obtcMainNet72hParams)
		cfg.ObtcMainNet72h = true
		cfg.ReuseMainNetDB72h = true
		path := blockDbPath(cfg.DbType)
		db, err := database.Create("ffldb", path, wire.MainNet)
		require.NoError(t, err)
		_, err = blockchain.New(&blockchain.Config{DB: db, ChainParams: &chaincfg.MainNetParams,
			TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20})
		require.NoError(t, err)
		require.NoError(t, db.Close())
		db, err = loadBlockDB()
		require.NoError(t, err)
		defer db.Close()
		require.ErrorContains(t, verifyObtcMainNet72hDatabase(db), "below fork anchor")
		cfg.ReuseMainNetDB72h = false
		require.NoError(t, verifyObtcMainNet72hDatabase(db))
		require.Equal(t, wire.ObtcMainNet72h, blockDbNetwork())
		require.Equal(t, filepath.Join(cfg.DataDir, "blocks_ffldb"), blockDbPath(cfg.DbType))
	})
}

func TestNodeDatabasePaths(t *testing.T) {
	startupDBPath(t, &obtcRegTestParams)
	cfg.ObtcRegTest = true
	require.Equal(t, chaincfg.ObtcRegTestParams.Net, blockDbNetwork())
	require.Equal(t, filepath.Join(cfg.DataDir, "blocks_sqlite.db"), blockDbPath("sqlite"))
	db, err := loadBlockDB()
	require.NoError(t, err)
	saved := writeEstimate(t, db, 0)
	locked, err := loadBlockDB()
	require.Error(t, err)
	require.Nil(t, locked)
	require.NoError(t, db.Close())
	db, err = loadBlockDB()
	require.NoError(t, err)
	require.Equal(t, saved, storedEstimate(t, db))
	require.NoError(t, db.Close())
}

func TestNodeDatabaseRegressionReset(t *testing.T) {
	startupDBPath(t, &regressionNetParams)
	cfg.RegressionTest = true
	path := blockDbPath("ffldb")
	require.NoError(t, removeRegressionDB(path))
	require.NoError(t, os.MkdirAll(cfg.DataDir, 0700))
	require.NoError(t, os.WriteFile(path, []byte("test"), 0600))
	child := filepath.Join(path, "child")
	if _, err := os.Stat(child); !os.IsNotExist(err) {
		require.Error(t, removeRegressionDB(child))
	}
	require.NoError(t, removeRegressionDB(path))
	require.NoFileExists(t, path)
	db, err := loadBlockDB()
	require.NoError(t, err)
	writeEstimate(t, db, 0)
	require.NoError(t, db.Close())
	db, err = loadBlockDB()
	require.NoError(t, err)
	require.Empty(t, storedEstimate(t, db))
	require.NoError(t, db.Close())
}

// Keep the actual index buckets and model only the prior pruning decision
// and transaction boundary. Startup must evaluate everything in one view.
type startupPruneView struct {
	database.DB
	views             int
	pruned            bool
	viewErr, pruneErr error
}
type startupPruneTx struct {
	database.Tx
	view *startupPruneView
}

func (tx startupPruneTx) BeenPruned() (bool, error) {
	return tx.view.pruned, tx.view.pruneErr
}
func (v *startupPruneView) View(fn func(database.Tx) error) error {
	v.views++
	if v.viewErr != nil {
		return v.viewErr
	}
	return v.DB.View(func(tx database.Tx) error { return fn(startupPruneTx{tx, v}) })
}

func TestNodeDatabasePruning(t *testing.T) {
	for _, tc := range []struct {
		name          string
		pruned, prune bool
		present       string
		option        string
		wantErr       string
	}{
		{"unpruned", false, false, "", "", ""},
		{"enable pruning", false, true, "", "", ""},
		{"reopen pruned", true, true, "filters", "", ""},
		{"pruned without filters", true, true, "", "nocfilters", ""},
		{"cannot stop pruning", true, false, "", "", "--prune"},
		{"no historical tx index", true, true, "", "txindex", "--txindex"},
		{"no historical address index", true, true, "", "addrindex", "--addrindex"},
		{"cannot enable filters", true, true, "", "", "--nocfilters"},
		{"cannot abandon filters", true, true, "filters", "nocfilters", "--dropcfindex"},
		{"prune with stale filters", false, true, "filters", "nocfilters", "--dropcfindex"},
		{"drop address first", false, true, "both", "", "--dropaddrindex"},
		{"drop transactions", false, true, "tx", "", "--droptxindex"},
		{"unpruned indexes", false, false, "both", "", ""},
		{"unpruned filter opt out", false, false, "filters", "nocfilters", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := startupDB(t)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				switch tc.present {
				case "filters":
					return indexers.NewCfIndex(db, activeNetParams.Params).Create(tx)
				case "both":
					if err := indexers.NewAddrIndex(db, activeNetParams.Params).Create(tx); err != nil {
						return err
					}
					fallthrough
				case "tx":
					return indexers.NewTxIndex(db).Create(tx)
				}
				return nil
			}))
			v := &startupPruneView{DB: db, pruned: tc.pruned}
			if tc.prune {
				cfg.Prune = pruneMinSize
			}
			cfg.NoCFilters = tc.option == "nocfilters"
			cfg.TxIndex = tc.option == "txindex"
			cfg.AddrIndex = tc.option == "addrindex"
			err := checkPruning(v, cfg)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			require.Equal(t, 1, v.views)
		})
	}
	t.Run("transaction errors", func(t *testing.T) {
		db := startupDB(t)
		injected := errors.New("cannot read pruning state")
		for _, v := range []*startupPruneView{{DB: db, viewErr: injected}, {DB: db, pruneErr: injected}} {
			require.ErrorIs(t, checkPruning(v, cfg), injected)
			require.Equal(t, 1, v.views)
		}
	})
}

func TestNodeMainReuseMaintenance(t *testing.T) {
	args := nodeMainArgs(t)
	args = slices.DeleteFunc(args, func(arg string) bool { return arg == "--obtcregtest" })
	os.Args = append(args, "--obtcmainnet72h", "--obtcmainnet72hreusemainnetdb",
		"--droptxindex", "--dropcfindex")
	path := filepath.Join(defaultHomeDir, "data", netName(&mainNetParams), "blocks_ffldb")
	require.ErrorContains(t, btcdMain(nil), "open obtcmainnet72h mainnet database")
	require.NoDirExists(t, path)
	require.Nil(t, logRotator)

	// A local genesis-only fixture has indexes, but has not reached
	// the fork. Both must survive a premature maintenance request.
	db, err := database.Create("ffldb", path, wire.MainNet)
	require.NoError(t, err)
	params := &chaincfg.MainNetParams
	manager := indexers.NewManager(db, []indexers.Indexer{
		indexers.NewTxIndex(db), indexers.NewCfIndex(db, params),
	})
	_, err = blockchain.New(&blockchain.Config{
		DB: db, ChainParams: params, TimeSource: blockchain.NewMedianTime(),
		UtxoCacheMaxSize: 1 << 20, IndexManager: manager,
	})
	require.NoError(t, db.Close())
	require.NoError(t, err)
	// The profile preflight must use the same path as the database
	// opener when the rehearsal shares an existing mainnet directory.
	blockFile := filepath.Join(path, "000000000.fdb")
	original, err := os.ReadFile(blockFile)
	require.NoError(t, err)
	require.NotEmpty(t, original)
	baseArgs := os.Args
	untouched := filepath.Join(defaultHomeDir, "previous.cpu")
	require.NoError(t, os.WriteFile(untouched, []byte("previous"), 0600))
	for _, flags := range [][]string{
		{"--cpuprofile=" + blockFile},
		{"--memprofile=" + blockFile},
		{"--cpuprofile=" + untouched, "--traceprofile=" + blockFile},
	} {
		os.Args = append(slices.Clone(baseArgs), flags...)
		require.ErrorContains(t, btcdMain(nil), "block database")
		require.Nil(t, logRotator)
		data, err := os.ReadFile(blockFile)
		require.NoError(t, err)
		require.Equal(t, original, data)
		data, err = os.ReadFile(untouched)
		require.NoError(t, err)
		require.Equal(t, "previous", string(data))
	}
	os.Args = baseArgs
	for range 2 {
		require.ErrorContains(t, btcdMain(nil), "below fork anchor")
		require.Nil(t, logRotator)
		require.NoDirExists(t, cfg.DataDir)
		db, err = database.Open("ffldb", path, wire.MainNet)
		require.NoError(t, err)
		var indexes indexers.IndexState
		err = db.View(func(tx database.Tx) error {
			indexes = indexers.InitializedIndexes(tx)
			_, err := tx.FetchBlock(params.GenesisHash)
			return err
		})
		require.NoError(t, db.Close())
		require.NoError(t, err)
		require.Equal(t, indexers.IndexState{TxIndex: true, CfIndex: true}, indexes)
	}
}

// A legacy database beside an active ffldb should be reported without
// changing either the selected chain or the inactive data.
func TestNodeAlternateDatabaseNotice(t *testing.T) {
	args := append(restartMiningArgs(t), "--debuglevel=warn")
	net := netName(&obtcRegTestParams)
	base := filepath.Join(defaultHomeDir, "data", net)
	sqlite := filepath.Join(base, "blocks_sqlite.db")
	leveldb := filepath.Join(base, "blocks_leveldb")
	current := filepath.Join(leveldb, "CURRENT")
	legacyFile(t, sqlite, "old sqlite")
	legacyFile(t, current, "old leveldb")

	var tip blockchain.BestState
	withRestartNode(t, args, func(s *server) {
		generateRestartBlocks(t, s, 3)
		tip = *s.chain.BestSnapshot()
	})
	log, err := os.ReadFile(filepath.Join(defaultHomeDir, "logs", net, defaultLogFilename))
	require.NoError(t, err)
	for _, want := range []string{
		"multiple block chain databases", filepath.Join(base, "blocks_ffldb"),
		sqlite, leveldb,
	} {
		require.Contains(t, string(log), want)
	}
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, tip.Hash, s.chain.BestSnapshot().Hash)
		require.Equal(t, tip.Height, s.chain.BestSnapshot().Height)
		generateRestartBlocks(t, s, 1)
		require.EqualValues(t, 4, s.chain.BestSnapshot().Height)
	})
	checkLegacyFile(t, sqlite, "old sqlite")
	checkLegacyFile(t, current, "old leveldb")
}
