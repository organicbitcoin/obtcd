// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && obtcprunetest && (darwin || linux)

// Use the original daemon settings, block-file size, storage, mining and
// validation entry points through multiple real pruning cycles.
package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestSharedRollingPrune(t *testing.T) {
	const chainHeight = int32(3550)
	const filled = 940000
	args := sharedArgs(t, true)

	params := &chaincfg.ObtcRegTestParams

	var data struct {
		FirstKept                                     []int32
		FirstRetained, FirstPruneAt, OldBodiesMissing int32
		RawBlockBytes                                 int64
	}
	type old struct {
		hash   chainhash.Hash
		script []byte
		point  wire.OutPoint
		amount int64
	}
	history := make([]old, chainHeight+1)
	var before expiryForkState

	measure := func() ([]int64, int64) {
		files, err := filepath.Glob(filepath.Join(blockDbPath(cfg.DbType), "*.fdb"))
		require.NoError(t, err)
		var sizes []int64
		var total int64
		for _, p := range files {
			st, e := os.Stat(p)
			if os.IsNotExist(e) {
				continue
			}
			require.NoError(t, e)
			sizes = append(sizes, st.Size())
			total += st.Size()
		}
		return sizes, total
	}
	withRestartNode(t, args, func(s *server) {
		require.NotNil(t, s.expiryIndex)
		require.EqualValues(t, 1536, cfg.Prune)
		require.True(t, cfg.ExpiryIndex)
		require.True(t, sharedutxo.Managed(s.db))
		// Maintain the mandatory expiry commitment. Defer the optional REAP
		// transaction until after the first restart to keep old outputs live.
		policy := mining.Policy{BlockMinWeight: cfg.BlockMinWeight, BlockMaxWeight: cfg.BlockMaxWeight, BlockMinSize: cfg.BlockMinSize, BlockMaxSize: cfg.BlockMaxSize, BlockPrioritySize: cfg.BlockPrioritySize, TxMinFreeFee: cfg.minRelayTxFee}
		g := mining.NewBlkTmplGenerator(&policy, s.chainParams, s.txMemPool, s.chain, s.timeSource, s.sigCache, s.hashCache)
		g.SetExpiryCommitmentSource(s.expiryIndex)
		padding := make([]byte, filled)
		padding[0] = txscript.OP_RETURN
		padding[1] = txscript.OP_PUSHDATA4
		binary.LittleEndian.PutUint32(padding[2:], filled-6)
		require.True(t, txscript.IsUnspendable(padding))
		for h := int32(1); h <= chainHeight; h++ {
			tpl, e := g.NewBlockTemplate(cfg.miningAddrs[0])
			require.NoError(t, e)
			require.Equal(t, h, tpl.Height)
			msg := tpl.Block
			require.Len(t, msg.Transactions, 1)
			cb := msg.Transactions[0]
			cb.AddTxOut(wire.NewTxOut(0, padding))
			require.NoError(t, g.UpdateExtraNonce(msg, h, uint64(h)))
			// Normal regtest proof checking. No fast-add or no-PoW flags.
			block := btcutil.NewBlock(msg)
			for blockchain.CheckProofOfWork(block, params.PowLimit) != nil {
				msg.Header.Nonce++
				require.Less(t, msg.Header.Nonce, uint32(1000))
				block = btcutil.NewBlock(msg)
			}
			orphan, e := s.syncManager.ProcessBlock(block, blockchain.BFNone)
			require.NoError(t, e)
			require.False(t, orphan)
			best := s.chain.BestSnapshot()
			require.Equal(t, h, best.Height)
			require.Equal(t, *block.Hash(), best.Hash)
			history[h] = old{best.Hash, bytes.Clone(cb.TxOut[0].PkScript), wire.OutPoint{Hash: *block.Transactions()[0].Hash(), Index: 0}, cb.TxOut[0].Value}
			data.RawBlockBytes += int64(msg.SerializeSize())
			_, size := measure()
			if h%200 == 0 || h == 1 {
				t.Logf("verified full-size regtest block %d, block files %d", h, size)
			}
			ci, err := s.chain.ChainInfo()
			require.NoError(t, err)
			if ci.PruneHeight > 1 && (len(data.FirstKept) == 0 || ci.PruneHeight != data.FirstKept[len(data.FirstKept)-1]) {
				if data.FirstPruneAt == 0 {
					data.FirstPruneAt = h
				}
				data.FirstKept = append(data.FirstKept, ci.PruneHeight)
			}
		}
		ci, e := s.chain.ChainInfo()
		require.NoError(t, e)
		require.True(t, ci.Pruned)
		require.Greater(t, ci.PruneHeight, int32(1))
		data.FirstRetained = ci.PruneHeight
		before = restartExpiryState(t, s)
		require.Len(t, before.Candidates, int(chainHeight))
	})

	var last chainhash.Hash
	var grown sharedResult
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, before, restartExpiryState(t, s))
		info, e := s.chain.ChainInfo()
		require.NoError(t, e)
		require.Equal(t, data.FirstRetained, info.PruneHeight)
		for h := int32(1); h < data.FirstRetained; h++ {
			hash, e := s.chain.BlockHashByHeight(h)
			require.NoError(t, e)
			require.Equal(t, history[h].hash, *hash)
			_, e = s.chain.BlockByHeight(h)
			require.True(t, rpcBlockMissing(e))
			u, e := s.chain.FetchUtxoEntry(history[h].point)
			require.NoError(t, e)
			require.NotNil(t, u)
			require.Equal(t, history[h].script, u.PkScript())
			require.Equal(t, history[h].amount, u.Amount())
			require.True(t, u.IsCoinBase())
			require.Equal(t, h, u.BlockHeight())
			data.OldBodiesMissing++
		}
		require.NoError(t, s.db.View(func(tx database.Tx) error {
			guards := tx.Metadata().Bucket([]byte("shared-undo-guards-v1"))
			require.NotNil(t, guards)
			for h := int32(1); h <= chainHeight; h++ {
				if h < data.FirstRetained {
					require.Nil(t, guards.Get(history[h].hash[:]))
				} else {
					require.Len(t, guards.Get(history[h].hash[:]), 64)
				}
			}
			return nil
		}))
		require.Error(t, s.chain.InvalidateBlock(&history[data.FirstRetained].hash))
		require.Equal(t, before, restartExpiryState(t, s))
		first := generateRestartBlocks(t, s, 1)
		last = *first.Hash()
		require.GreaterOrEqual(t, len(first.Transactions()), 2)
		require.Equal(t, history[1].point, first.Transactions()[1].MsgTx().TxIn[0].PreviousOutPoint)
		generateRestartBlocks(t, s, 3)
		gone, e := s.chain.FetchUtxoEntry(history[1].point)
		require.NoError(t, e)
		require.True(t, gone == nil || gone.IsSpent())
		grown = sharedRead(t, s)
		t.Logf("first kept=%d first prune at=%d retained transitions=%v missing bodies verified=%d bytes written=%d first REAP inputs=%d", data.FirstRetained, data.FirstPruneAt, data.FirstKept, data.OldBodiesMissing, data.RawBlockBytes, len(first.Transactions()[1].MsgTx().TxIn))
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, grown, sharedRead(t, s))
		require.NoError(t, s.chain.InvalidateBlock(&last))
		require.Equal(t, before, restartExpiryState(t, s))
		u, e := s.chain.FetchUtxoEntry(history[1].point)
		require.NoError(t, e)
		require.NotNil(t, u)
		require.Equal(t, history[1].amount, u.Amount())
		require.Equal(t, history[1].script, u.PkScript())
		require.EqualValues(t, 1, u.BlockHeight())
		require.True(t, u.IsCoinBase())
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, before, restartExpiryState(t, s))
		require.NoError(t, s.chain.ReconsiderBlock(&last))
		require.Equal(t, grown, sharedRead(t, s))
		files, sz := measure()
		t.Logf("real pruned files=%v retained=%d recovered tip=%d", files, sz, grown.Snapshot.TipHeight)
	})
}
