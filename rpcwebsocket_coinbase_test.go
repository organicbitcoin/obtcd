// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"math"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Coinbase inputs never redeem a prior output, even when a client has
// supplied the null outpoint. The outputs remain eligible for matching.
func TestWSCoinbaseDoesNotSpend(t *testing.T) {
	c := watchClient(t)
	params := c.server.cfg.ChainParams
	m := c.server.ntfnMgr
	addr := witnessWatch(t, params)
	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	null := wire.OutPoint{Index: math.MaxUint32}
	msg := wire.NewMsgTx(1)
	msg.AddTxIn(wire.NewTxIn(&null, []byte{1, 1}, nil))
	msg.AddTxOut(wire.NewTxOut(42, script))
	block := btcutil.NewBlock(&wire.MsgBlock{Transactions: []*wire.MsgTx{msg}})
	block.SetHeight(1)
	tx := block.Transactions()[0]
	clients := map[chan struct{}]*wsClient{c.quit: c}
	output := wire.OutPoint{Hash: *tx.Hash()}

	t.Run("filtered block", func(t *testing.T) {
		c.filterData = newWSClientFilter(nil, []*wire.OutPoint{&null})
		require.Empty(t, m.subscribedClients(tx, clients))
		got, err := rescanBlockFilter(c.filterData, make(map[wire.OutPoint]struct{}), block, params, nil)
		require.NoError(t, err)
		require.Empty(t, got)
	})
	t.Run("spent watch", func(t *testing.T) {
		client := watchClient(t)
		ops := map[wire.OutPoint]map[chan struct{}]*wsClient{null: {client.quit: client}}
		client.spentRequests[null] = struct{}{}
		m.notifyForTxIns(ops, tx, block)
		require.Empty(t, client.ntfnChan)
		require.Contains(t, client.spentRequests, null)
		require.Contains(t, ops, null)
	})
	t.Run("rescan", func(t *testing.T) {
		client := watchClient(t)
		keys := &rescanKeys{addrs: map[string]struct{}{addr.EncodeAddress(): {}}, unspent: map[wire.OutPoint]struct{}{null: {}}}
		rescanBlock(client, keys, block)
		require.Equal(t, btcjson.NewRecvTxNtfn(txHexString(msg), blockDetails(block, 0)), nextRescanNotification(t, client))
		require.Empty(t, client.ntfnChan)
		require.Contains(t, keys.unspent, null)
		require.Contains(t, keys.unspent, output)
	})
	t.Run("matching output", func(t *testing.T) {
		c.filterData = newWSClientFilter([]btcutil.Address{addr}, []*wire.OutPoint{&null})
		require.Contains(t, m.subscribedClients(tx, clients), c.quit)
		require.True(t, c.filterData.existsUnspentOutPoint(&output))
		matches := make(map[wire.OutPoint]struct{})
		got, err := rescanBlockFilter(c.filterData, matches, block, params, nil)
		require.NoError(t, err)
		require.Equal(t, []string{txHexString(msg)}, got)
		require.Contains(t, matches, output)
	})
}

func TestWSOutpointBatch(t *testing.T) {
	for _, hash := range []string{"", "not-hex"} {
		t.Run("hash="+hash, func(t *testing.T) {
			c := watchClient(t)
			op := btcjson.OutPoint{Hash: (chainhash.Hash{1}).String(), Index: 0}
			data := []btcjson.OutPoint{op, {Hash: hash, Index: 1}}
			_, err := handleNotifySpent(c, btcjson.NewNotifySpentCmd(data))
			var rpcErr *btcjson.RPCError
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, btcjson.ErrRPCDecodeHexString, rpcErr.Code)
			_, err = handleStopNotifySpent(c, btcjson.NewStopNotifySpentCmd(data))
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, btcjson.ErrRPCDecodeHexString, rpcErr.Code)
			_, err = handleLoadTxFilter(c, btcjson.NewLoadTxFilterCmd(true, nil, data))
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, btcjson.ErrRPCInvalidParameter, rpcErr.Code)
			require.Nil(t, c.filterData)
			require.Empty(t, c.server.ntfnMgr.queueNotification)
			c, cmd := newRescanClient(t)
			end := c.server.cfg.Chain.BestSnapshot().Hash.String()
			cmd.EndBlock, cmd.OutPoints = &end, data
			_, err = handleRescan(c, cmd)
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, btcjson.ErrRPCDecodeHexString, rpcErr.Code)
			require.Empty(t, c.ntfnChan)
		})
	}

	t.Run("same point", func(t *testing.T) {
		c := watchClient(t)
		op := btcjson.OutPoint{Hash: (chainhash.Hash{1}).String(), Index: 1}
		other := btcjson.OutPoint{Hash: op.Hash, Index: 2}
		data := []btcjson.OutPoint{op, other, op, {Hash: "1", Index: 1}}
		q := c.server.ntfnMgr.queueNotification
		_, err := handleNotifySpent(c, btcjson.NewNotifySpentCmd(data))
		require.NoError(t, err)
		require.Len(t, q, 1)
		got := (<-q).(*notificationRegisterSpent)
		require.Equal(t, []*wire.OutPoint{{Hash: chainhash.Hash{1}, Index: 1}, {Hash: chainhash.Hash{1}, Index: 2}}, got.ops)
		_, err = handleStopNotifySpent(c, btcjson.NewStopNotifySpentCmd(data))
		require.NoError(t, err)
		require.Len(t, q, 2)
		for _, point := range got.ops {
			require.Equal(t, point, (<-q).(*notificationUnregisterSpent).op)
		}
	})
}
