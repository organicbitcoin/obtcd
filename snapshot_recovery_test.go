// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/internal/testsnapshot"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Exercise the entire rollback window and both sides of the expiry
// boundary. The original creation block is absent from the receiver.
func TestSnapshotExpiryBoundary(t *testing.T) {
	ctx := context.Background()
	params := &chaincfg.ObtcRegTestParams
	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	defer key.Zero()
	addr, err := btcutil.NewAddressPubKeyHash(btcutil.Hash160(key.PubKey().SerializeCompressed()), params)
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	flags := append(nodeMainArgs(t), "--miningaddr="+addr.EncodeAddress(),
		"--prune=1536", "--nocfilters", "--expiryindex")
	var old wire.OutPoint
	var original, base expiryForkState
	var firstSuccessor *btcutil.Block
	withRestartNode(t, flags, func(s *server) {
		block := generateRestartBlocks(t, s, 2)
		old = wire.OutPoint{Hash: *block.Transactions()[0].Hash(), Index: 0}
		generateRestartBlocks(t, s, 120)
		base = restartExpiryState(t, s)
		firstSuccessor = generateRestartBlocks(t, s, 1)
		generateRestartBlocks(t, s, 287)
		original = restartExpiryState(t, s)
	})
	src := blockDbPath(cfg.DbType)
	path := filepath.Join(t.TempDir(), "boundary.obs")
	pack, err := testsnapshot.Pack(ctx, src, path, params, 0)
	require.NoError(t, err)
	require.EqualValues(t, 122, pack.Base)
	require.EqualValues(t, 410, pack.Height)
	args := append(snapshotArgs(t), "--snapshotsource="+path, "--snapshotpin="+pack.Pin)
	checkCoin := func(s *server, live bool) {
		_, err := s.chain.BlockByHeight(2)
		require.True(t, rpcBlockMissing(err))
		u, err := s.chain.FetchUtxoEntry(old)
		require.NoError(t, err)
		if !live {
			require.True(t, u == nil || u.IsSpent())
			return
		}
		require.NotNil(t, u)
		require.False(t, u.IsSpent())
		require.True(t, u.IsCoinBase())
		require.EqualValues(t, 2, u.BlockHeight())
		require.EqualValues(t, 5000000000, u.Amount())
		require.Equal(t, script, u.PkScript())
	}
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, original, restartExpiryState(t, s))
		checkCoin(s, false)
		require.NoError(t, s.chain.InvalidateBlock(firstSuccessor.Hash()))
		require.Equal(t, base, restartExpiryState(t, s))
		checkCoin(s, true)
		t.Logf("restored height-2 output without its block body after 288 detaches to %d", pack.Base)
	})
	require.NoError(t, os.Remove(path))
	var fork, spentState, reapedState expiryForkState
	spend := wire.NewMsgTx(wire.TxVersion)
	spend.AddTxIn(wire.NewTxIn(&old, nil, nil))
	spend.AddTxOut(wire.NewTxOut(5000000000-10000, script))
	spend.TxIn[0].SignatureScript, err = txscript.SignatureScript(
		spend, 0, script, txscript.SigHashOBTCReplayProtection|txscript.SigHashAll, key, true,
	)
	require.NoError(t, err)
	var signed, alternative *btcutil.Block
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, base, restartExpiryState(t, s))
		generateRestartBlocks(t, s, 22)
		fork = restartExpiryState(t, s)
		checkCoin(s, true)
		accepted, err := s.txMemPool.ProcessTransaction(btcutil.NewTx(spend.Copy()), false, false, 0)
		require.NoError(t, err)
		require.Len(t, accepted, 1)
		signed = generateRestartBlocks(t, s, 1)
		require.EqualValues(t, 145, signed.Height())
		match := false
		for _, tx := range signed.Transactions()[1:] {
			if *tx.Hash() == spend.TxHash() {
				match = true
			}
		}
		require.True(t, match)
		checkCoin(s, false)
		spentState = restartExpiryState(t, s)
		t.Log("branch A accepted ordinary signed spend at 145, the last height before expiry")
		require.NoError(t, s.chain.InvalidateBlock(signed.Hash()))
		require.Equal(t, fork, restartExpiryState(t, s))
		checkCoin(s, true)
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, fork, restartExpiryState(t, s))
		alternative = generateRestartBlocks(t, s, 1)
		require.EqualValues(t, 145, alternative.Height())
		require.NotEqual(t, signed.Hash(), alternative.Hash())
		checkCoin(s, true)
		accepted, err := s.txMemPool.ProcessTransaction(btcutil.NewTx(spend.Copy()), false, false, 0)
		require.ErrorContains(t, err, "non-reap transaction spends expired utxo")
		require.Empty(t, accepted)
		checkCoin(s, true)
		block := generateRestartBlocks(t, s, 1)
		require.EqualValues(t, 146, block.Height())
		found := false
		for _, tx := range block.Transactions()[1:] {
			require.NotEqual(t, spend.TxHash(), *tx.Hash())
			msg := tx.MsgTx()
			if len(msg.TxIn) != 1 || msg.TxIn[0].PreviousOutPoint != old {
				continue
			}
			for _, out := range msg.TxOut {
				if bytes.Equal(out.PkScript, script) && out.Value == 3500000000 {
					found = true
				}
			}
		}
		require.True(t, found)
		checkCoin(s, false)
		reapedState = restartExpiryState(t, s)
		t.Log("branch B rejected the ordinary spend at 146 and refunded the original script via REAP")
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, reapedState, restartExpiryState(t, s))
		require.NoError(t, s.chain.InvalidateBlock(alternative.Hash()))
		checkCoin(s, true)
		require.NoError(t, s.chain.ReconsiderBlock(signed.Hash()))
		require.Equal(t, spentState, restartExpiryState(t, s))
		checkCoin(s, false)
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, spentState, restartExpiryState(t, s))
		require.NoError(t, s.chain.ReconsiderBlock(alternative.Hash()))
		require.Equal(t, reapedState, restartExpiryState(t, s))
		require.NoError(t, s.chain.ReconsiderBlock(firstSuccessor.Hash()))
		require.Equal(t, original, restartExpiryState(t, s))
	})
	result, err := testsnapshot.State(ctx, blockDbPath(cfg.DbType), params, 0)
	require.NoError(t, err)
	require.Equal(t, pack.State, result.State)
	require.Equal(t, pack.Undo, result.Undo)
	require.Equal(t, pack.Outputs, result.Outputs)
	require.NotNil(t, result.Mirror)
	require.Equal(t, pack.Root, result.Mirror.Root)
	t.Logf("restored height %d with identical primary, expiry and undo state %s", result.Height, result.State)
}

// The same 143 blocks advance the ordinary node. The last one would make
// the test snapshot's 128 MiB audit impossible on the next restart.
func TestSnapshotCapacity(t *testing.T) {
	const firstHeight = 410
	p := &chaincfg.ObtcRegTestParams
	ctx := context.Background()
	original := snapshotArgs(t)
	withRestartNode(t, original, func(s *server) { generateRestartBlocks(t, s, firstHeight) })
	src := blockDbPath(cfg.DbType)
	path := filepath.Join(t.TempDir(), "initial.obs")
	pack, err := testsnapshot.Pack(ctx, src, path, p, 0)
	require.NoError(t, err)
	args := append(snapshotArgs(t), "--snapshotsource="+path, "--snapshotpin="+pack.Pin)
	var expected expiryForkState
	var lastHeight int32
	var last *btcutil.Block
	stream, err := os.CreateTemp(t.TempDir(), "blocks")
	require.NoError(t, err)
	defer func() { require.NoError(t, stream.Close()) }()
	withRestartNode(t, args, func(s *server) {
		policy := mining.Policy{
			BlockMinWeight: cfg.BlockMinWeight, BlockMaxWeight: cfg.BlockMaxWeight,
			BlockMinSize: cfg.BlockMinSize, BlockMaxSize: cfg.BlockMaxSize,
			BlockPrioritySize: cfg.BlockPrioritySize, TxMinFreeFee: cfg.minRelayTxFee,
		}
		g := mining.NewBlkTmplGenerator(&policy, s.chainParams,
			s.txMemPool, s.chain, s.timeSource, s.sigCache, s.hashCache)
		g.SetExpiryCommitmentSource(s.expiryIndex)
		// 940,000 bytes of parseable output scripts per block. The test
		// never spends these outputs. The ordinary node accepts the block.
		builder := txscript.NewScriptBuilder()
		for range 19 {
			builder.AddData(make([]byte, 496)).AddOp(txscript.OP_DROP)
		}
		script, err := builder.AddData(make([]byte, 495)).AddOp(txscript.OP_DROP).
			AddOp(txscript.OP_TRUE).Script()
		require.NoError(t, err)
		require.Len(t, script, 10000)
		require.False(t, txscript.IsUnspendable(script))
		for count := 1; count <= 143; count++ {
			tpl, err := g.NewBlockTemplate(cfg.miningAddrs[0])
			require.NoError(t, err)
			msg := tpl.Block
			require.Len(t, msg.Transactions, 1)
			for i := 0; i < 94; i++ {
				msg.Transactions[0].AddTxOut(wire.NewTxOut(0, script))
			}
			require.NoError(t, g.UpdateExtraNonce(msg, tpl.Height, uint64(tpl.Height)))
			block := btcutil.NewBlock(msg)
			for blockchain.CheckProofOfWork(block, p.PowLimit) != nil {
				msg.Header.Nonce++
				require.Less(t, msg.Header.Nonce, uint32(1000))
				block = btcutil.NewBlock(msg)
			}
			require.NoError(t, msg.Serialize(stream))
			prior := s.chain.BestSnapshot()
			orphan, err := s.syncManager.ProcessBlock(block, blockchain.BFNone)
			if err != nil {
				require.ErrorContains(t, err, "test snapshot startup audit capacity exceeded")
				require.Equal(t, 143, count)
				require.Equal(t, prior, s.chain.BestSnapshot())
				lastHeight = prior.Height
				last = block
				expected = restartExpiryState(t, s)
				require.Equal(t, lastHeight, expected.Snapshot.TipHeight)
				t.Logf("retained height %d with %d UTXOs after %v", lastHeight, len(expected.Candidates), err)
				break
			}
			require.False(t, orphan)
			require.Equal(t, *block.Hash(), s.chain.BestSnapshot().Hash)
			if count%32 == 0 {
				t.Logf("integrated %d large blocks (at least %d live script bytes)", count, count*940000)
			}
		}
	})
	require.EqualValues(t, 552, lastHeight)
	dst := blockDbPath(cfg.DbType)
	before, err := testsnapshot.State(ctx, dst, p, 0)
	require.NoError(t, err)
	require.NotNil(t, before.Mirror)
	require.Equal(t, before.Root, before.Mirror.Root)
	require.Equal(t, before.Height, lastHeight)
	require.NoError(t, os.Remove(path))
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, expected, restartExpiryState(t, s))
		require.Equal(t, lastHeight, s.chain.BestSnapshot().Height)
	})
	after, err := testsnapshot.State(ctx, dst, p, 0)
	require.NoError(t, err)
	require.Equal(t, before, after)
	t.Logf("retained state %s across restart", after.State)
	_, err = stream.Seek(0, io.SeekStart)
	require.NoError(t, err)
	withRestartNode(t, original, func(s *server) {
		for i := 1; i <= 143; i++ {
			if i == 143 {
				require.Equal(t, expected, restartExpiryState(t, s))
			}
			block, err := btcutil.NewBlockFromReader(stream)
			require.NoError(t, err)
			orphan, err := s.syncManager.ProcessBlock(block, blockchain.BFNone)
			require.NoError(t, err)
			require.False(t, orphan)
		}
		require.EqualValues(t, 553, s.chain.BestSnapshot().Height)
		require.Equal(t, *last.Hash(), s.chain.BestSnapshot().Hash)
	})
}
