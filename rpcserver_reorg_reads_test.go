// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math"
	"math/big"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// An output in the last block and another at height one give two distinct
// ways to detect a response assembled from different chain views.
func TestRPCReadSnapshotsAcrossReorg(t *testing.T) {
	saved := cfg
	t.Cleanup(func() { cfg = saved })
	cfg = &config{ObtcRegTest: true}
	s := newPreviewRPC(t, 2, 2)
	chain := s.cfg.Chain
	parent := chain.BestSnapshot()
	first, err := chain.BlockByHeight(1)
	require.NoError(t, err)
	addr, err := btcutil.NewAddressPubKeyHash(bytes.Repeat([]byte{9}, 20), s.cfg.ChainParams)
	require.NoError(t, err)
	tmpl, err := s.cfg.Generator.NewBlockTemplate(addr)
	require.NoError(t, err)
	processExpiryBlock(t, s, tmpl.Block, true)
	tip := chain.BestSnapshot()
	coinbase := btcutil.NewTx(tmpl.Block.Transactions[0])
	op := wire.OutPoint{Hash: *coinbase.Hash()}
	expectedScript := bytes.Clone(coinbase.MsgTx().TxOut[0].PkScript)
	noPool := false
	older := btcjson.NewGetTxOutCmd(first.Transactions()[0].Hash().String(), 0, &noPool)
	latest := btcjson.NewGetTxOutCmd(op.Hash.String(), 0, &noPool)
	heights := map[string]int64{parent.Hash.String(): int64(parent.Height), tip.Hash.String(): int64(tip.Height)}
	work := make(map[int32]string)
	sum := new(big.Int)
	for h := int32(0); h <= tip.Height; h++ {
		block, err := chain.BlockByHeight(h)
		require.NoError(t, err)
		sum.Add(sum, blockchain.CalcWork(block.MsgBlock().Header.Bits))
		work[h] = fmt.Sprintf("%064x", sum)
	}

	// Preserve a caller-owned view for the full lifetime of the test.
	savedView, err := chain.FetchUtxoView(coinbase)
	require.NoError(t, err)
	read := func() {
		t.Helper()
		// Each read may observe either state independently.
		status, err := handleGetBlockChainInfo(s, nil, nil)
		require.NoError(t, err)
		info := status.(*btcjson.GetBlockChainInfoResult)
		require.Contains(t, heights, info.BestBlockHash)
		require.EqualValues(t, heights[info.BestBlockHash], info.Blocks)
		require.Equal(t, work[info.Blocks], info.ChainWork)
		output, err := handleGetTxOut(s, older, nil)
		require.NoError(t, err)
		require.NotNil(t, output)
		confirmed := output.(*btcjson.GetTxOutResult)
		require.Contains(t, heights, confirmed.BestBlock)
		require.Equal(t, heights[confirmed.BestBlock], confirmed.Confirmations)
		output, err = handleGetTxOut(s, latest, nil)
		require.NoError(t, err)
		if output != nil {
			last := output.(*btcjson.GetTxOutResult)
			require.Equal(t, tip.Hash.String(), last.BestBlock)
			require.EqualValues(t, 1, last.Confirmations)
			require.True(t, last.Coinbase)
			require.Equal(t, addr.EncodeAddress(), last.ScriptPubKey.Address)
			require.Equal(t, hex.EncodeToString(expectedScript), last.ScriptPubKey.Hex)
		}

		view, err := chain.FetchUtxoView(coinbase)
		require.NoError(t, err)
		entry := view.LookupEntry(op)
		switch *view.BestHash() {
		case tip.Hash:
			require.NotNil(t, entry)
			require.False(t, entry.IsSpent())
			require.Equal(t, expectedScript, entry.PkScript())
			// Neither the old view nor the live cache should observe this.
			entry.PkScript()[0] ^= 0xff
			entry.Spend()
		case parent.Hash:
			require.True(t, entry == nil || entry.IsSpent())
		default:
			t.Fatalf("unexpected view tip %s", view.BestHash())
		}
		original := savedView.LookupEntry(op)
		require.Equal(t, &tip.Hash, savedView.BestHash())
		require.False(t, original.IsSpent())
		require.Equal(t, expectedScript, original.PkScript())

		header, err := handleGetBlockHeader(s, btcjson.NewGetBlockHeaderCmd(parent.Hash.String(), nil), nil)
		require.NoError(t, err)
		h := header.(btcjson.GetBlockHeaderVerboseResult)
		if h.Confirmations == 1 {
			require.Empty(t, h.NextHash)
		} else {
			require.EqualValues(t, 2, h.Confirmations)
			require.Equal(t, tip.Hash.String(), h.NextHash)
		}
	}

	checkTip := func(best *blockchain.BestState) {
		t.Helper()
		hash, err := handleGetBestBlockHash(s, nil, nil)
		require.NoError(t, err)
		require.Equal(t, best.Hash.String(), hash)
		count, err := handleGetBlockCount(s, nil, nil)
		require.NoError(t, err)
		require.EqualValues(t, best.Height, count)
		result, err := handleGetBlockChainInfo(s, nil, nil)
		require.NoError(t, err)
		info := result.(*btcjson.GetBlockChainInfoResult)
		require.Equal(t, best.Hash.String(), info.BestBlockHash)
		require.Equal(t, best.Height, info.Blocks)
		require.Equal(t, best.Height, info.Headers)
		require.Equal(t, s.cfg.ChainParams.Name, info.Chain)
		tips, err := handleGetChainTips(s, nil, nil)
		require.NoError(t, err)
		want := []btcjson.GetChainTipsResult{{Height: best.Height, Hash: best.Hash.String(), Status: "active"}}
		if best.Hash == parent.Hash {
			want = append(want, btcjson.GetChainTipsResult{Height: tip.Height, Hash: tip.Hash.String(), BranchLen: 1, Status: "invalid"})
		}
		require.ElementsMatch(t, want, tips)
		got, err := handleGetTxOut(s, latest, nil)
		require.NoError(t, err)
		require.Equal(t, best.Hash == tip.Hash, got != nil)
		read()
	}
	checkTip(tip)
	var wg sync.WaitGroup
	defer wg.Wait()
	for range 6 {
		for _, best := range []*blockchain.BestState{parent, tip} {
			done := make(chan error, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				if best.Hash == parent.Hash {
					_, err := handleInvalidateBlock(s, btcjson.NewInvalidateBlockCmd(tip.Hash.String()), nil)
					done <- err
				} else {
					_, err := handleReconsiderBlock(s, btcjson.NewReconsiderBlockCmd(tip.Hash.String()), nil)
					done <- err
				}
			}()
			read()
			require.NoError(t, <-done)
			require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))
			checkTip(best)
		}
	}
}

func TestRPCBlockReadBoundaries(t *testing.T) {
	s := newPreviewRPC(t, 2, 1)
	chain := s.cfg.Chain
	tip := chain.BestSnapshot().Hash
	block, err := chain.BlockByHash(&tip)
	require.NoError(t, err)
	raw, err := block.Bytes()
	require.NoError(t, err)
	var header bytes.Buffer
	require.NoError(t, block.MsgBlock().Header.Serialize(&header))
	no := false
	zero := 0
	// Raw responses keep their original bytes after detachment.
	for range 2 {
		reply, err := handleGetBlock(s, btcjson.NewGetBlockCmd(tip.String(), &zero), nil)
		require.NoError(t, err)
		require.Equal(t, hex.EncodeToString(raw), reply)
		reply, err = handleGetBlockHeader(s, btcjson.NewGetBlockHeaderCmd(tip.String(), &no), nil)
		require.NoError(t, err)
		require.Equal(t, hex.EncodeToString(header.Bytes()), reply)
		if chain.MainChainHasBlock(&tip) {
			require.NoError(t, chain.InvalidateBlock(&tip))
		}
	}

	first, err := chain.BlockByHeight(1)
	require.NoError(t, err)
	for _, op := range []wire.OutPoint{
		{Hash: *first.Transactions()[0].Hash(), Index: math.MaxUint32},
		{Hash: *block.Transactions()[0].Hash()},
		{Hash: chainhash.Hash{0xff}},
	} {
		got, err := handleGetTxOut(s, btcjson.NewGetTxOutCmd(op.Hash.String(), op.Index, &no), nil)
		require.NoError(t, err)
		require.Nil(t, got)
	}
	_, blockErr := handleGetBlock(s, btcjson.NewGetBlockCmd("zz", nil), nil)
	_, headerErr := handleGetBlockHeader(s, btcjson.NewGetBlockHeaderCmd("zz", nil), nil)
	_, outputErr := handleGetTxOut(s, btcjson.NewGetTxOutCmd("zz", 0, &no), nil)
	for _, err := range []error{blockErr, headerErr, outputErr} {
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, btcjson.RPCErrorCode(btcjson.ErrRPCDecodeHexString), rpcErr.Code)
	}
}
