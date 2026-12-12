// Synthetic startup check. No running node or external block data.
package main

import (
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

func TestIndexAfterColdRestart(t *testing.T) {
	control := restartExpiryIndex(t, true)
	recovered := restartExpiryIndex(t, false)
	if recovered != control {
		t.Fatalf("recovered root %x, clean root %x", recovered, control)
	}
}

// Create the index for the first time on disk after either a normal
// shutdown or a restart with one block still in the lost in-memory cache.
func restartExpiryIndex(t *testing.T, flush bool) [expiryindex.AccumulatorDigestSize]byte {
	t.Helper()
	params := chaincfg.ObtcRegTestParams
	path := filepath.Join(t.TempDir(), "restart")
	db, err := database.Create("ffldb", path, params.Net)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if db != nil {
			db.Close()
		}
	}()
	cfg := &blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		UtxoCacheMaxSize: 8 << 20,
		SigCache:         txscript.NewSigCache(100),
		HashCache:        txscript.NewHashCache(100),
	}
	chain, err := blockchain.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	gen := mining.NewBlkTmplGenerator(
		&mining.Policy{BlockMaxWeight: 3_000_000}, &params,
		emptyRPCTxSource{}, chain, cfg.TimeSource, cfg.SigCache, cfg.HashCache,
	)
	tmpl, err := gen.NewBlockTemplate(nil)
	if err != nil {
		t.Fatal(err)
	}
	block := btcutil.NewBlock(tmpl.Block)
	block.SetHeight(1)
	if main, orphan, err := chain.ProcessBlock(block, blockchain.BFNoPoWCheck); err != nil || !main || orphan {
		t.Fatalf("fixture %v %v %v", main, orphan, err)
	}
	if flush {
		if err := chain.FlushUtxoCache(blockchain.FlushRequired); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := blockchain.BestSnapshotFromDB(db)
	if err != nil || snap.UTXOStateHash == nil || (*snap.UTXOStateHash == snap.Hash) != flush {
		t.Fatalf("invalid fixture: %v %v", snap, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = database.Open("ffldb", path, params.Net)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := expiryindex.NewExpiryIndex(db, &params)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DB = db
	cfg.ReapPrefixSource = idx
	cfg.IndexManager = indexers.NewManager(db, []indexers.Indexer{idx})
	cfg.IndexManagerSetup = func(c *blockchain.BlockChain) error {
		idx.SetChainAccessor(blockchain.NewExpiryChainAccessor(c))
		return nil
	}
	restarted, err := blockchain.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	disk, err := blockchain.BestSnapshotFromDB(db)
	if err != nil || disk.UTXOStateHash == nil || *disk.UTXOStateHash != disk.Hash {
		t.Fatalf("UTXO snapshot not current: %+v %v", disk, err)
	}
	state, err := idx.GetAccumulatorSnapshot()
	if err != nil || state.TipHash != disk.Hash {
		t.Fatalf("index is not at the recovered tip: %+v %v", state, err)
	}
	actual := 0
	if err := restarted.ForEachUTXO(func(_ wire.OutPoint, _ int32) error { actual++; return nil }); err != nil {
		t.Fatal(err)
	}
	stats, err := idx.GetStats()
	if err != nil {
		t.Fatal(err)
	}
	if actual != 1 || stats.TipHeight != 1 || int(stats.TotalUTXOs) != actual {
		t.Fatalf("indexed tip=%d actual UTXOs=%d indexed UTXOs=%d", stats.TipHeight, actual, stats.TotalUTXOs)
	}
	candidates, err := idx.ReapPrefixCandidates(145, 10)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("recovered queue after flush=%v: %v, %v", flush, candidates, err)
	}
	return state.Root
}
