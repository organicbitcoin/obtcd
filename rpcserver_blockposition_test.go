// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

func TestRPCBlockPosition(t *testing.T) {
	s := newPreviewRPC(t, 3, 0)
	chain := s.cfg.Chain
	parent, err := chain.BlockHashByHeight(1)
	require.NoError(t, err)
	block, err := chain.BlockByHeight(2)
	require.NoError(t, err)
	tip := chain.BestSnapshot().Hash

	check := func(hash *chainhash.Hash, height int32, confirmations int64, next string) {
		t.Helper()
		header, err := handleGetBlockHeader(s, btcjson.NewGetBlockHeaderCmd(hash.String(), nil), nil)
		require.NoError(t, err)
		h := header.(btcjson.GetBlockHeaderVerboseResult)
		require.Equal(t, height, h.Height)
		require.Equal(t, confirmations, h.Confirmations)
		require.Equal(t, next, h.NextHash)
		for _, v := range []int{1, 2} {
			reply, err := handleGetBlock(s, btcjson.NewGetBlockCmd(hash.String(), &v), nil)
			require.NoError(t, err)
			b := reply.(btcjson.GetBlockVerboseResult)
			require.EqualValues(t, height, b.Height)
			require.Equal(t, confirmations, b.Confirmations)
			require.Equal(t, next, b.NextHash)
			if v == 2 {
				require.NotEmpty(t, b.RawTx)
				for _, tx := range b.RawTx {
					require.Equal(t, hash.String(), tx.BlockHash)
					require.EqualValues(t, max(0, confirmations), tx.Confirmations)
				}
			}
		}
	}

	check(parent, 1, 3, block.Hash().String())
	check(block.Hash(), 2, 2, tip.String())
	check(&tip, 3, 1, "")

	// A stored competing block has a height but no active successor.
	msg := block.MsgBlock().Copy()
	msg.Header.Nonce++
	other := btcutil.NewBlock(msg)
	main, orphan, err := chain.ProcessBlock(other, blockchain.BFNoPoWCheck)
	require.NoError(t, err)
	require.False(t, main || orphan)
	check(other.Hash(), 2, -1, "")
	_, err = chain.BlockHeightByHash(other.Hash())
	require.Error(t, err)

	// Moving the active tip onto the competing branch changes both
	// siblings' positions and the parent successor.
	require.NoError(t, chain.InvalidateBlock(block.Hash()))
	check(block.Hash(), 2, -1, "")
	check(&tip, 3, -1, "")
	check(parent, 1, 2, other.Hash().String())
	check(other.Hash(), 2, 1, "")
	require.NoError(t, chain.ReconsiderBlock(block.Hash()))
	check(block.Hash(), 2, 2, tip.String())
	check(&tip, 3, 1, "")
	check(other.Hash(), 2, -1, "")
}

func TestRPCUnknownBlockPosition(t *testing.T) {
	s := newPreviewRPC(t, 0, 0)
	hash := (chainhash.Hash{0xab}).String()
	v := 1
	_, blockErr := handleGetBlock(s, btcjson.NewGetBlockCmd(hash, &v), nil)
	_, headerErr := handleGetBlockHeader(s, btcjson.NewGetBlockHeaderCmd(hash, nil), nil)
	for _, err := range []error{blockErr, headerErr} {
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, btcjson.ErrRPCBlockNotFound, rpcErr.Code)
	}
}
