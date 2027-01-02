// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && obtcprunetest && (darwin || linux)

// A 144-block expiry window is shorter than the minimum disk prune target
// on regtest. Use private side blocks to fill the first files without
// moving the active tip. Compare both outcomes with a complete ordinary
// store that sees exactly the same active blocks and no side fillers.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestSharedSpendPrunedOutput(t *testing.T) {
	p := &chaincfg.ObtcRegTestParams
	key, e := btcec.NewPrivateKey()
	require.NoError(t, e)
	defer key.Zero()
	addr, e := btcutil.NewAddressPubKeyHash(btcutil.Hash160(key.PubKey().SerializeCompressed()), p)
	require.NoError(t, e)
	locking, e := txscript.PayToAddrScript(addr)
	require.NoError(t, e)
	args := append(nodeMainArgs(t), "--miningaddr="+addr.EncodeAddress(), "--prune=1536", "--nocfilters", "--expiryindex", "--sharedutxo")
	var old wire.OutPoint
	var past []*btcutil.Block
	var a, b, successor *btcutil.Block
	var base, paid, alt, refund sharedResult
	var pruneHeight int32
	var sizes int64
	var bodies int
	check := func(s *server, live, available bool) {
		t.Helper()
		_, e := s.chain.BlockByHeight(2)
		if available {
			require.NoError(t, e)
		} else {
			require.True(t, rpcBlockMissing(e))
		}
		u, e := s.chain.FetchUtxoEntry(old)
		require.NoError(t, e)
		if !live {
			require.True(t, u == nil || u.IsSpent())
			return
		}
		require.NotNil(t, u)
		require.False(t, u.IsSpent())
		require.True(t, u.IsCoinBase())
		require.EqualValues(t, 5000000000, u.Amount())
		require.EqualValues(t, 2, u.BlockHeight())
		require.Equal(t, locking, u.PkScript())
	}
	withRestartNode(t, args, func(s *server) {
		second := generateRestartBlocks(t, s, 2)
		old = wire.OutPoint{Hash: *second.Transactions()[0].Hash()}
		check(s, true, true)
		policy := mining.Policy{BlockMinWeight: cfg.BlockMinWeight, BlockMaxWeight: cfg.BlockMaxWeight, BlockMinSize: cfg.BlockMinSize, BlockMaxSize: cfg.BlockMaxSize, BlockPrioritySize: cfg.BlockPrioritySize, TxMinFreeFee: cfg.minRelayTxFee}
		g := mining.NewBlkTmplGenerator(&policy, s.chainParams, s.txMemPool, s.chain, s.timeSource, s.sigCache, s.hashCache)
		g.SetExpiryCommitmentSource(s.expiryIndex)
		tpl, e := g.NewBlockTemplate(addr)
		require.NoError(t, e)
		require.EqualValues(t, 3, tpl.Height)
		padding := make([]byte, 940000)
		padding[0] = txscript.OP_RETURN
		padding[1] = txscript.OP_PUSHDATA4
		binary.LittleEndian.PutUint32(padding[2:], uint32(len(padding)-6))
		tpl.Block.Transactions[0].AddTxOut(wire.NewTxOut(0, padding))
		// Retain small copies of the active blocks for the independent control.
		mineSharedTestBlocks(t, s, 106)
		for h := int32(1); h <= 108; h++ {
			block, e := s.chain.BlockByHeight(h)
			require.NoError(t, e)
			past = append(past, btcutil.NewBlock(block.MsgBlock().Copy()))
		}
		original := sharedRead(t, s)
		for i := 1; i <= 1715; i++ {
			msg := tpl.Block.Copy()
			require.NoError(t, g.UpdateExtraNonce(msg, 3, uint64(i)))
			block := btcutil.NewBlock(msg)
			for blockchain.CheckProofOfWork(block, p.PowLimit) != nil {
				msg.Header.Nonce++
				require.Less(t, msg.Header.Nonce, uint32(1000))
				block = btcutil.NewBlock(msg)
			}
			main, orphan, e := s.chain.ProcessBlock(block, blockchain.BFNone)
			require.NoError(t, e)
			require.False(t, main || orphan)
			bodies++
			if i%500 == 0 {
				t.Logf("stored %d private side blocks, active height %d", i, s.chain.BestSnapshot().Height)
			}
		}
		require.Equal(t, original, sharedRead(t, s))
		files, e := filepath.Glob(filepath.Join(blockDbPath(cfg.DbType), "*.fdb"))
		require.NoError(t, e)
		for _, f := range files {
			st, e := os.Stat(f)
			require.NoError(t, e)
			sizes += st.Size()
		}
		require.Greater(t, sizes, int64(1536<<20))
		mineSharedTestBlocks(t, s, 36)
		info, e := s.chain.ChainInfo()
		require.NoError(t, e)
		pruneHeight = info.PruneHeight
		require.Greater(t, pruneHeight, int32(2))
		require.LessOrEqual(t, pruneHeight, int32(109))
		for h := int32(109); h <= 144; h++ {
			block, e := s.chain.BlockByHeight(h)
			require.NoError(t, e)
			past = append(past, btcutil.NewBlock(block.MsgBlock().Copy()))
		}
		require.Len(t, past, 144)
		check(s, true, false)
		base = sharedRead(t, s)
		t.Logf("pruned first kept=%d backed by %d stored bytes", pruneHeight, sizes)
	})
	// Only locally generated test rewards and a throwaway regtest key.
	spend := wire.NewMsgTx(wire.TxVersion)
	spend.AddTxIn(wire.NewTxIn(&old, nil, nil))
	spend.AddTxOut(wire.NewTxOut(5000000000-10000, locking))
	spend.TxIn[0].SignatureScript, e = txscript.SignatureScript(spend, 0, locking, txscript.SigHashOBTCReplayProtection|txscript.SigHashAll, key, true)
	require.NoError(t, e)
	key.Zero()
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, base, sharedRead(t, s))
		check(s, true, false)
		accepted, e := s.txMemPool.ProcessTransaction(btcutil.NewTx(spend.Copy()), false, false, 0)
		require.NoError(t, e)
		require.Len(t, accepted, 1)
		a = generateRestartBlocks(t, s, 1)
		require.EqualValues(t, 145, a.Height())
		found := false
		for _, tx := range a.Transactions()[1:] {
			if *tx.Hash() == spend.TxHash() {
				found = true
			}
		}
		require.True(t, found)
		paid = sharedRead(t, s)
		check(s, false, false)
		require.NoError(t, s.chain.InvalidateBlock(a.Hash()))
		require.Equal(t, base, sharedRead(t, s))
		check(s, true, false)
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, base, sharedRead(t, s))
		check(s, true, false)
		b = generateRestartBlocks(t, s, 1)
		require.EqualValues(t, 145, b.Height())
		require.NotEqual(t, a.Hash(), b.Hash())
		alt = sharedRead(t, s)
		check(s, true, false)
		accepted, e := s.txMemPool.ProcessTransaction(btcutil.NewTx(spend.Copy()), false, false, 0)
		require.ErrorContains(t, e, "non-reap transaction spends expired utxo")
		require.Empty(t, accepted)
		check(s, true, false)
		require.Equal(t, alt, sharedRead(t, s))
		successor = generateRestartBlocks(t, s, 1)
		require.EqualValues(t, 146, successor.Height())
		found := false
		for _, tx := range successor.Transactions()[1:] {
			require.NotEqual(t, *tx.Hash(), spend.TxHash())
			m := tx.MsgTx()
			if len(m.TxIn) != 1 || m.TxIn[0].PreviousOutPoint != old {
				continue
			}
			for _, o := range m.TxOut {
				if bytes.Equal(o.PkScript, locking) && o.Value == 3500000000 {
					found = true
				}
			}
		}
		require.True(t, found)
		check(s, false, false)
		refund = sharedRead(t, s)
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, refund, sharedRead(t, s))
		check(s, false, false)
		require.NoError(t, s.chain.InvalidateBlock(b.Hash()))
		require.Equal(t, base, sharedRead(t, s))
		check(s, true, false)
		require.NoError(t, s.chain.ReconsiderBlock(a.Hash()))
		require.Equal(t, paid, sharedRead(t, s))
		check(s, false, false)
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, paid, sharedRead(t, s))
		require.NoError(t, s.chain.ReconsiderBlock(b.Hash()))
		require.Equal(t, refund, sharedRead(t, s))
		check(s, false, false)
	})
	// This node has every creation body. It receives no synthetic side blocks.
	regular := append(nodeMainArgs(t), "--nocfilters", "--expiryindex")
	withRestartNode(t, regular, func(s *server) {
		accept := func(v *btcutil.Block, expect bool) {
			main, orphan, e := s.chain.ProcessBlock(btcutil.NewBlock(v.MsgBlock().Copy()), blockchain.BFNone)
			require.NoError(t, e)
			require.False(t, orphan)
			require.Equal(t, expect, main)
		}
		for _, v := range past {
			accept(v, true)
		}
		require.Equal(t, base, sharedRead(t, s))
		check(s, true, true)
		accept(a, true)
		require.Equal(t, paid, sharedRead(t, s))
		check(s, false, true)
		require.NoError(t, s.chain.InvalidateBlock(a.Hash()))
		require.Equal(t, base, sharedRead(t, s))
		accept(b, true)
		require.Equal(t, alt, sharedRead(t, s))
		check(s, true, true)
		accept(successor, true)
		require.Equal(t, refund, sharedRead(t, s))
		check(s, false, true)
	})
	withRestartNode(t, regular, func(s *server) { require.Equal(t, refund, sharedRead(t, s)); check(s, false, true) })
	digest := func(x sharedResult) string {
		b, e := json.Marshal(x)
		require.NoError(t, e)
		return fmt.Sprintf("%x", sha256.Sum256(b))
	}
	t.Logf("signedPrune sides=%d prePruneBytes=%d firstKept=%d source=2 lastSpend=145 expiry=146 sourceAmount=5000000000 refundAmount=3500000000 base=%s spent=%s alternative=%s refunded=%s", bodies, sizes, pruneHeight, digest(base), digest(paid), digest(alt), digest(refund))
}
