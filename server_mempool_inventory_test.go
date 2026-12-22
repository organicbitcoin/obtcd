// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/bloom"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func inventoryServer(t *testing.T) (*server, *mempool.TxDesc, *mempool.TxDesc) {
	t.Helper()
	old := cfg
	cfg = &config{TrickleInterval: 10 * time.Millisecond, BanThreshold: 100}
	t.Cleanup(func() { cfg = old })
	rpc, pool := newMempoolRPC(t, 3)
	s := &server{chain: rpc.cfg.Chain, db: rpc.cfg.DB, chainParams: rpc.cfg.ChainParams, txMemPool: pool,
		services: wire.SFNodeNetwork | wire.SFNodeWitness | wire.SFNodeBloom}
	first, err := s.chain.BlockByHeight(1)
	require.NoError(t, err)
	spend := func(i uint32, value int64) *mempool.TxDesc {
		t.Helper()
		op := wire.OutPoint{Hash: *first.Transactions()[0].Hash(), Index: i}
		msg := wire.NewMsgTx(1)
		msg.AddTxIn(wire.NewTxIn(&op, nil, nil))
		msg.AddTxOut(wire.NewTxOut(value, []byte{txscript.OP_TRUE}))
		msg.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))
		accepted, err := pool.ProcessTransaction(btcutil.NewTx(msg), false, false, 0)
		require.NoError(t, err)
		require.Len(t, accepted, 1)
		return accepted[0]
	}
	low, high := spend(0, 800), spend(1, 500)
	require.Greater(t, high.FeePerKB, low.FeePerKB)
	require.Positive(t, low.FeePerKB)
	return s, low, high
}

func TestServerMempoolFilters(t *testing.T) {
	s, low, high := inventoryServer(t)
	checkPool := func(t *testing.T, c *responsePeer, rate int64, want ...*mempool.TxDesc) {
		t.Helper()
		require.Empty(t, c.exchange(t, wire.NewMsgFeeFilter(rate)))
		got := c.exchange(t, wire.NewMsgMemPool())
		if len(want) == 0 {
			require.Empty(t, got)
			return
		}
		require.Len(t, got, 1)
		expected := make([]*wire.InvVect, len(want))
		for i, desc := range want {
			expected[i] = wire.NewInvVect(wire.InvTypeTx, desc.Tx.Hash())
		}
		require.ElementsMatch(t, expected, got[0].(*wire.MsgInv).InvList)
	}
	t.Run("equal and above", func(t *testing.T) {
		c := connectResponsePeer(t, s)
		checkPool(t, c, low.FeePerKB, low, high)
		checkPool(t, c, low.FeePerKB+1, high)
		checkPool(t, c, high.FeePerKB, high)
	})
	t.Run("reset and isolation", func(t *testing.T) {
		a, b := connectResponsePeer(t, s), connectResponsePeer(t, s)
		checkPool(t, a, high.FeePerKB+1)
		checkPool(t, b, 0, low, high)
		checkPool(t, a, 0, low, high)
	})
	t.Run("fee and bloom intersection", func(t *testing.T) {
		c := connectResponsePeer(t, s)
		filter := bloom.NewFilter(2, 42, 0.000001, wire.BloomUpdateNone)
		filter.Add(low.Tx.Hash()[:])
		require.Empty(t, c.exchange(t, filter.MsgFilterLoad()))
		checkPool(t, c, 0, low)
		checkPool(t, c, high.FeePerKB)
		require.Empty(t, c.exchange(t, wire.NewMsgFilterAdd(high.Tx.Hash()[:])))
		checkPool(t, c, high.FeePerKB, high)
	})
}

func TestServerInventoryData(t *testing.T) {
	s, low, high := inventoryServer(t)
	c := connectResponsePeer(t, s)
	first, err := s.chain.BlockByHeight(1)
	require.NoError(t, err)
	second, err := s.chain.BlockByHeight(2)
	require.NoError(t, err)
	// An explicit getdata is independent of the fee filter on announcements.
	require.Empty(t, c.exchange(t, wire.NewMsgFeeFilter(high.FeePerKB+1)))
	unknown := chainhash.Hash{0xee}
	missTx := wire.NewInvVect(wire.InvTypeTx, &unknown)
	missBlock := wire.NewInvVect(wire.InvTypeWitnessBlock, &unknown)
	batch := wire.NewMsgGetData()
	batch.InvList = []*wire.InvVect{
		wire.NewInvVect(wire.InvTypeBlock, first.Hash()), missTx,
		wire.NewInvVect(wire.InvTypeWitnessTx, low.Tx.Hash()), missBlock,
		wire.NewInvVect(wire.InvTypeTx, high.Tx.Hash()),
		wire.NewInvVect(wire.InvTypeWitnessBlock, second.Hash()),
	}
	got := c.exchange(t, batch)
	require.Len(t, got, 5)
	require.Equal(t, *first.Hash(), got[0].(*wire.MsgBlock).BlockHash())
	require.Equal(t, *low.Tx.Hash(), got[1].(*wire.MsgTx).TxHash())
	require.Equal(t, *high.Tx.Hash(), got[2].(*wire.MsgTx).TxHash())
	require.Equal(t, *second.Hash(), got[3].(*wire.MsgBlock).BlockHash())
	require.Equal(t, []*wire.InvVect{missTx, missBlock}, got[4].(*wire.MsgNotFound).InvList)

	req := inventoryRequest(wire.InvTypeFilteredBlock, first.Hash())
	require.Empty(t, c.exchange(t, req))
	f := bloom.NewFilter(1, 0, 0.000001, wire.BloomUpdateNone)
	require.Empty(t, c.exchange(t, f.MsgFilterLoad()))
	got = c.exchange(t, req)
	require.Len(t, got, 1)
	require.Equal(t, *first.Hash(), got[0].(*wire.MsgMerkleBlock).Header.BlockHash())
	coinbase := first.Transactions()[0]
	require.Empty(t, c.exchange(t, wire.NewMsgFilterAdd(coinbase.Hash()[:])))
	for _, kind := range []wire.InvType{wire.InvTypeFilteredBlock, wire.InvTypeFilteredWitnessBlock} {
		got = c.exchange(t, inventoryRequest(kind, first.Hash()))
		require.Len(t, got, 2)
		require.Equal(t, *first.Hash(), got[0].(*wire.MsgMerkleBlock).Header.BlockHash())
		require.Equal(t, *coinbase.Hash(), got[1].(*wire.MsgTx).TxHash())
	}
	missing := inventoryRequest(wire.InvTypeFilteredBlock, &unknown)
	got = c.exchange(t, missing)
	require.Len(t, got, 1)
	require.Equal(t, missing.InvList, got[0].(*wire.MsgNotFound).InvList)
	require.Empty(t, c.exchange(t, wire.NewMsgFilterClear()))
	require.Empty(t, c.exchange(t, req))
}

func TestServerPeerRelay(t *testing.T) {
	s, low, high := inventoryServer(t)
	a, b := connectResponsePeer(t, s), connectResponsePeer(t, s)
	state := &peerState{
		inboundPeers:  map[int32]*serverPeer{a.local.ID(): a.local},
		outboundPeers: map[int32]*serverPeer{b.local.ID(): b.local},
	}
	require.Equal(t, 2, state.Count())
	next := func(c *responsePeer) wire.Message {
		t.Helper()
		select {
		case got := <-c.events:
			return got
		case <-time.After(5 * time.Second):
			t.Fatal("relay timed out")
		}
		return nil
	}
	// One peer selects the higher fee, the other only the first hash.
	require.Empty(t, a.exchange(t, wire.NewMsgFeeFilter(high.FeePerKB)))
	filter := bloom.NewFilter(2, 42, 0.000001, wire.BloomUpdateNone)
	filter.Add(low.Tx.Hash()[:])
	require.Empty(t, b.exchange(t, filter.MsgFilterLoad()))
	for _, desc := range []*mempool.TxDesc{low, high} {
		s.handleRelayInvMsg(state, relayMsg{*wire.NewInvVect(wire.InvTypeTx, desc.Tx.Hash()), desc})
	}
	for client, desc := range map[*responsePeer]*mempool.TxDesc{a: high, b: low} {
		expected := wire.NewInvVect(wire.InvTypeTx, desc.Tx.Hash())
		require.Equal(t, []*wire.InvVect{expected}, next(client).(*wire.MsgInv).InvList)
	}

	require.Empty(t, a.exchange(t, wire.NewMsgSendHeaders()))
	tip := s.chain.BestSnapshot()
	block, err := s.chain.BlockByHash(&tip.Hash)
	require.NoError(t, err)
	inv := wire.NewInvVect(wire.InvTypeBlock, &tip.Hash)
	s.handleRelayInvMsg(state, relayMsg{*inv, block.MsgBlock().Header})
	headers := next(a).(*wire.MsgHeaders)
	require.Len(t, headers.Headers, 1)
	require.Equal(t, tip.Hash, headers.Headers[0].BlockHash())
	require.Equal(t, []*wire.InvVect{inv}, next(b).(*wire.MsgInv).InvList)

	announce := wire.NewMsgHeaders()
	s.handleBroadcastMsg(state, &broadcastMsg{message: announce, excludePeers: []*serverPeer{a.local}})
	require.Empty(t, a.exchange(t, wire.NewMsgFeeFilter(0)))
	require.Empty(t, next(b).(*wire.MsgHeaders).Headers)

	// Only the other peer announcing the same hash is updated.
	earlier := block.MsgBlock().Header.PrevBlock
	a.local.UpdateLastAnnouncedBlock(&tip.Hash)
	b.local.UpdateLastAnnouncedBlock(&earlier)
	previous := a.local.LastBlock()
	update := updatePeerHeightsMsg{newHash: tip.Hash, newHeight: tip.Height, originPeer: a.local.Peer}
	s.handleUpdatePeerHeights(state, update)
	require.Equal(t, previous, a.local.LastBlock())
	require.Equal(t, &earlier, b.local.LastAnnouncedBlock())
	b.local.UpdateLastAnnouncedBlock(&tip.Hash)
	s.handleUpdatePeerHeights(state, update)
	require.Equal(t, tip.Height, b.local.LastBlock())
	require.Nil(t, b.local.LastAnnouncedBlock())
	require.Equal(t, &tip.Hash, a.local.LastAnnouncedBlock())
}
