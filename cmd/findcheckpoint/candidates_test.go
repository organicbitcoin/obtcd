// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"math"
	"os"
	"path/filepath"
	"sync/atomic"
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

func checkpointConfig(t *testing.T) string {
	t.Helper()
	oldArgs, oldParams, oldCfg := os.Args, activeNetParams, cfg
	t.Cleanup(func() { os.Args, activeNetParams, cfg = oldArgs, oldParams, oldCfg })
	home := t.TempDir()
	activeNetParams = &chaincfg.RegressionNetParams
	cfg = &config{DataDir: filepath.Join(home, netName(activeNetParams)), DbType: defaultDbType, NumCandidates: 5}
	return home
}

type checkpointDB struct {
	database.DB
	reads atomic.Int64
}

func (db *checkpointDB) View(fn func(database.Tx) error) error {
	db.reads.Add(1)
	return db.DB.View(fn)
}

// Mine only on the private regression chain. A nonstandard output at
// height four lets the candidate scan exercise its filtering path.
func extendCheckpointChain(t *testing.T, chain *blockchain.BlockChain, tip int32) {
	t.Helper()
	for height := chain.BestSnapshot().Height + 1; height <= tip; height++ {
		script, err := txscript.NewScriptBuilder().AddInt64(int64(height)).AddOp(txscript.OP_0).Script()
		require.NoError(t, err)
		tx := wire.NewMsgTx(1)
		tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex}, script, nil))
		output := append([]byte{txscript.OP_0, txscript.OP_DATA_20}, make([]byte, 20)...)
		if height == 4 {
			output = []byte{txscript.OP_TRUE}
		}
		tx.AddTxOut(wire.NewTxOut(blockchain.CalcBlockSubsidy(height, activeNetParams), output))
		header := wire.BlockHeader{
			Version: 4, PrevBlock: chain.BestSnapshot().Hash, MerkleRoot: tx.TxHash(),
			Timestamp: activeNetParams.GenesisBlock.Header.Timestamp.Add(time.Duration(height) * time.Second),
			Bits:      activeNetParams.PowLimitBits,
		}
		target := blockchain.CompactToBig(header.Bits)
		for {
			hash := header.BlockHash()
			if blockchain.HashToBig(&hash).Cmp(target) <= 0 {
				break
			}
			header.Nonce++
			if header.Nonce == 0 {
				t.Fatal("exhausted regtest nonce range")
			}
		}
		msg := wire.NewMsgBlock(&header)
		require.NoError(t, msg.AddTransaction(tx))
		main, orphan, err := chain.ProcessBlock(btcutil.NewBlock(msg), blockchain.BFNone)
		require.NoError(t, err, "height %d", height)
		require.True(t, main)
		require.False(t, orphan)
	}
}

func TestFindCheckpointCandidates(t *testing.T) {
	checkpointConfig(t)
	require.NoError(t, os.MkdirAll(cfg.DataDir, 0700))
	db, err := database.Create(cfg.DbType, filepath.Join(cfg.DataDir, blockDbNamePrefix+"_"+cfg.DbType), activeNetParams.Net)
	require.NoError(t, err)
	defer db.Close()
	counted := &checkpointDB{DB: db}
	chain, err := blockchain.New(&blockchain.Config{DB: counted, ChainParams: activeNetParams,
		TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20})
	require.NoError(t, err)
	const confirmations = blockchain.CheckpointConfirmations
	t.Run("unknown-hash", func(t *testing.T) {
		_, err := findCandidates(chain, &chainhash.Hash{0xff})
		require.Error(t, err)
	})
	for _, tc := range []struct {
		name  string
		tip   int32
		count int
		want  []int32
	}{
		{"too-short", confirmations - 1, 5, nil},
		{"genesis-ineligible", confirmations, 5, nil},
		{"first-block", confirmations + 1, 5, []int32{1}},
		{"skip-nonstandard", confirmations + 5, 5, []int32{5, 3, 2, 1}},
		{"stop-at-limit", confirmations + 5, 1, []int32{5}},
		{"newest-first", confirmations + 5, 2, []int32{5, 3}},
	} {
		extendCheckpointChain(t, chain, tc.tip)
		t.Run(tc.name, func(t *testing.T) {
			cfg.NumCandidates = tc.count
			counted.reads.Store(0)
			candidates, err := findCandidates(chain, &chain.BestSnapshot().Hash)
			if tc.tip < confirmations {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Len(t, candidates, len(tc.want))
			for i, height := range tc.want {
				want, err := chain.BlockHashByHeight(height)
				require.NoError(t, err)
				require.Equal(t, height, candidates[i].Height)
				require.Equal(t, *want, *candidates[i].Hash)
			}
			if tc.count == 1 {
				require.LessOrEqual(t, counted.reads.Load(), int64(1))
			}
		})
	}
}

func TestCandidateRange(t *testing.T) {
	const (
		depth   = blockchain.CheckpointConfirmations
		prev    = 100000
		minimum = prev + depth
	)
	cp := &chaincfg.Checkpoint{Height: prev}
	for _, tc := range []struct {
		name          string
		tip           int32
		last          *chaincfg.Checkpoint
		first, newest int32
		tooShort      bool
	}{
		{"short", depth - 1, nil, 0, 0, true},
		{"empty", depth, nil, 1, 0, false},
		{"first", depth + 1, nil, 1, 1, false},
		{"before-checkpoint", prev - 1, cp, 0, 0, true},
		{"before-minimum", minimum - 1, cp, 0, 0, true},
		{"at-minimum", minimum, cp, minimum, prev, false},
		{"one-short", minimum + depth - 1, cp, minimum, minimum - 1, false},
		{"exact-depth", minimum + depth, cp, minimum, minimum, false},
		{"additional-confirmations", minimum + depth + 1, cp, minimum, minimum + 1, false},
		{"height-limit", math.MaxInt32, &chaincfg.Checkpoint{Height: math.MaxInt32 - depth + 1}, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, newest, err := candidateRange(tc.tip, tc.last)
			if tc.tooShort {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.first, first)
			require.Equal(t, tc.newest, newest)
		})
	}
}
