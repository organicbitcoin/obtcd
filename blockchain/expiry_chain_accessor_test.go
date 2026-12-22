// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/blockchain/internal/testhelper"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestExpiryAccessorTracksActiveBranch(t *testing.T) {
	chain, _, done := utxoCacheTestChain(t.Name())
	defer done()
	source := NewExpiryChainAccessor(chain)
	parent := splitCoinbaseFixture(t, chain)
	cb := parent.MsgBlock().Transactions[0]
	original := wire.OutPoint{Hash: cb.TxHash()}
	sibling := wire.OutPoint{Hash: cb.TxHash(), Index: 1}
	spend := testhelper.MakeSpendableOutForTx(cb, 0)
	block, _, err := addBlock(chain, parent, []*testhelper.SpendableOut{&spend})
	require.NoError(t, err)
	journal, err := source.FetchSpendJournal(block)
	require.NoError(t, err)
	require.Len(t, journal, 1)
	require.True(t, journal[0].IsCoinBase)
	require.EqualValues(t, 1, journal[0].Height)
	require.EqualValues(t, 100, journal[0].Amount)
	require.Equal(t, cb.TxOut[0].PkScript, journal[0].PkScript)

	type coin struct {
		height int32
		amount int64
	}
	check := func(tip *btcutil.Block, want map[wire.OutPoint]coin) {
		t.Helper()
		require.NoError(t, chain.FlushUtxoCache(FlushRequired))
		require.Equal(t, tip.Height(), source.BestHeight())
		require.True(t, source.MainChainHasBlock(tip.Hash()))
		found, err := source.BlockByHeight(tip.Height())
		require.NoError(t, err)
		require.Equal(t, *tip.Hash(), *found.Hash())
		_, err = source.BlockByHeight(tip.Height() + 1)
		require.Error(t, err)

		seen := make(map[wire.OutPoint]coin)
		read := func(op wire.OutPoint, h int32, amount int64) error {
			require.NotContains(t, seen, op)
			seen[op] = coin{h, amount}
			return nil
		}
		require.NoError(t, source.ForEachUTXOWithAmount(read))
		require.Equal(t, want, seen)
		clear(seen)
		hash, err := source.ForEachUTXOAtTip(tip.Height(), read)
		require.NoError(t, err)
		require.Equal(t, *tip.Hash(), hash)
		require.Equal(t, want, seen)
		require.NoError(t, source.ForEachUTXO(func(op wire.OutPoint, h int32) error {
			require.Contains(t, seen, op)
			require.Equal(t, seen[op].height, h)
			delete(seen, op)
			return nil
		}))
		require.Empty(t, seen)
		stop := errors.New("stop after one output")
		visits := 0
		err = source.ForEachUTXO(func(wire.OutPoint, int32) error {
			visits++
			return stop
		})
		require.ErrorIs(t, err, stop)
		require.Equal(t, 1, visits)
	}
	next := block.MsgBlock().Transactions
	connected := map[wire.OutPoint]coin{
		sibling:                  {1, 12345},
		{Hash: next[0].TxHash()}: {2, next[0].TxOut[0].Value},
		{Hash: next[1].TxHash()}: {2, 99},
	}
	check(block, connected)
	require.NoError(t, chain.InvalidateBlock(block.Hash()))
	require.False(t, source.MainChainHasBlock(block.Hash()))
	check(parent, map[wire.OutPoint]coin{original: {1, 100}, sibling: {1, 12345}})
	require.NoError(t, chain.ReconsiderBlock(block.Hash()))
	check(block, connected)
	replayed, err := source.FetchSpendJournal(block)
	require.NoError(t, err)
	require.Equal(t, journal, replayed)
}
