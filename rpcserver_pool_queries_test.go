// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type capturePoolRelay struct {
	rpcserverConnManager
	sent   []*mempool.TxDesc
	replay []*wire.InvVect
	stored []interface{}
}

func (r *capturePoolRelay) RelayTransactions(txs []*mempool.TxDesc) { r.sent = append(r.sent, txs...) }
func (r *capturePoolRelay) AddRebroadcastInventory(iv *wire.InvVect, item interface{}) {
	r.replay = append(r.replay, iv)
	r.stored = append(r.stored, item)
}

// Exercise admission, orphan promotion, relay and RPC reads with a real
// mempool. The connection manager only records local calls.
func TestPoolRPCOrphanPromotion(t *testing.T) {
	s, pool := newMempoolRPC(t, 2)
	cm := &capturePoolRelay{}
	s.cfg.ConnMgr = cm
	notifications := make(chan interface{}, 8)
	s.ntfnMgr = &wsNotificationManager{queueNotification: notifications}
	s.gbtValueState = newGbtWorkState(s.cfg.TimeSource)
	s.gbtTxnState = newGbtWorkState(s.cfg.TimeSource)
	tip := s.cfg.Chain.BestSnapshot().Hash
	var waiters []chan struct{}
	for _, state := range []*gbtWorkState{s.gbtValueState, s.gbtTxnState} {
		state.Lock()
		state.prevHash = &tip
		state.lastGenerated = time.Now().Add(-(gbtRegenerateSeconds + 1) * time.Second)
		state.regenerateAt = state.lastGenerated.Add(gbtRegenerateSeconds * time.Second)
		waiters = append(waiters, state.templateUpdateChan(&tip, state.lastGenerated.UnixNano()))
		state.Unlock()
	}
	block, err := s.cfg.Chain.BlockByHeight(1)
	require.NoError(t, err)
	spend := func(hash chainhash.Hash, value int64) *btcutil.Tx {
		tx := wire.NewMsgTx(1)
		tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: hash}, nil, nil))
		tx.AddTxOut(wire.NewTxOut(value, []byte{txscript.OP_TRUE}))
		tx.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))
		return btcutil.NewTx(tx)
	}
	parent := spend(*block.Transactions()[0].Hash(), 800)
	child := spend(*parent.Hash(), 600)
	encode := func(tx *btcutil.Tx) string {
		t.Helper()
		data, err := messageToHex(tx.MsgTx())
		require.NoError(t, err)
		return data
	}
	send := func(data string) (interface{}, error) {
		return handleSendRawTransaction(s, &btcjson.SendRawTransactionCmd{HexTx: data}, nil)
	}
	check := func(t *testing.T, txs ...*btcutil.Tx) map[string]*btcjson.GetRawMempoolVerboseResult {
		t.Helper()
		var size int64
		ids := make([]string, 0, len(txs))
		for _, tx := range txs {
			ids = append(ids, tx.Hash().String())
			size += int64(tx.MsgTx().SerializeSize())
		}
		got, err := handleGetMempoolInfo(s, nil, nil)
		require.NoError(t, err)
		require.Equal(t, &btcjson.GetMempoolInfoResult{Size: int64(len(txs)), Bytes: size}, got)
		for _, verbose := range []*bool{nil, btcjson.Bool(false)} {
			got, err := handleGetRawMempool(s, btcjson.NewGetRawMempoolCmd(verbose), nil)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.ElementsMatch(t, ids, got)
		}
		got, err = handleGetRawMempool(s, btcjson.NewGetRawMempoolCmd(btcjson.Bool(true)), nil)
		require.NoError(t, err)
		entries := got.(map[string]*btcjson.GetRawMempoolVerboseResult)
		require.NotNil(t, entries)
		require.Len(t, entries, len(ids))
		for i, id := range ids {
			require.Contains(t, entries, id)
			require.EqualValues(t, txs[i].MsgTx().SerializeSize(), entries[id].Size)
			require.Equal(t, btcutil.Amount(200).ToBTC(), entries[id].Fee)
		}
		return entries
	}
	t.Run("empty-and-rejected", func(t *testing.T) {
		check(t)
		s.NotifyNewTransactions(nil)
		_, err := send("zz")
		requireQueryCode(t, err, btcjson.ErrRPCDecodeHexString)
		small := child.MsgTx().Copy()
		small.TxOut = small.TxOut[:1]
		_, err = send(encode(btcutil.NewTx(small)))
		requireQueryCode(t, err, btcjson.ErrRPCTxRejected)
		_, err = send(encode(child))
		requireQueryCode(t, err, btcjson.ErrRPCTxError)
		require.True(t, pool.IsEmpty())
		require.Empty(t, cm.sent)
		require.Empty(t, cm.replay)
		require.Empty(t, notifications)
	})
	_, err = pool.ProcessTransaction(child, true, false, 0)
	require.NoError(t, err)
	require.True(t, pool.IsOrphanInPool(child.Hash()))
	check(t)
	id, err := send(encode(parent))
	require.NoError(t, err)
	require.Equal(t, parent.Hash().String(), id)
	require.False(t, pool.IsOrphanInPool(child.Hash()))
	entries := check(t, parent, child)
	require.Empty(t, entries[parent.Hash().String()].Depends)
	require.Equal(t, []string{parent.Hash().String()}, entries[child.Hash().String()].Depends)
	t.Run("relay-and-notifications", func(t *testing.T) {
		require.Len(t, cm.sent, 2)
		require.Len(t, notifications, 2)
		for i, tx := range []*btcutil.Tx{parent, child} {
			require.Equal(t, tx.Hash(), cm.sent[i].Tx.Hash())
			msg := (<-notifications).(*notificationTxAcceptedByMempool)
			require.True(t, msg.isNew)
			require.Equal(t, tx.Hash(), msg.tx.Hash())
		}
		require.Equal(t, []*wire.InvVect{wire.NewInvVect(wire.InvTypeTx, parent.Hash())}, cm.replay)
		require.Len(t, cm.stored, 1)
		require.Same(t, cm.sent[0], cm.stored[0])
		for _, ch := range waiters {
			select {
			case <-ch:
			case <-time.After(3 * time.Second):
				t.Fatal("stale template stayed open")
			}
		}
	})
	queued := len(notifications)
	t.Run("lookup-and-duplicate", func(t *testing.T) {
		for _, tx := range []*btcutil.Tx{parent, child} {
			cmd := btcjson.NewGetRawTransactionCmd(strings.ToUpper(tx.Hash().String()), nil)
			data, err := handleGetRawTransaction(s, cmd, nil)
			require.NoError(t, err)
			require.Equal(t, encode(tx), data)
			cmd.Verbose = btcjson.Int(1)
			got, err := handleGetRawTransaction(s, cmd, nil)
			require.NoError(t, err)
			detail := got.(btcjson.TxRawResult)
			require.Equal(t, tx.Hash().String(), detail.Txid)
			require.Equal(t, tx.MsgTx().WitnessHash().String(), detail.Hash)
			require.Zero(t, detail.Confirmations)
			require.Empty(t, detail.BlockHash)
			require.Zero(t, detail.Blocktime)
			_, err = send(encode(tx))
			requireQueryCode(t, err, btcjson.ErrRPCTxRejected)
		}
		require.Len(t, cm.sent, 2)
		require.Len(t, cm.replay, 1)
		require.Len(t, notifications, queued)
	})
	pool.RemoveTransaction(parent, true)
	check(t)
	_, err = handleGetRawTransaction(s, btcjson.NewGetRawTransactionCmd(child.Hash().String(), nil), nil)
	requireQueryCode(t, err, btcjson.ErrRPCNoTxInfo)
	require.ErrorContains(t, err, "--txindex")
	_, err = handleGetRawTransaction(s, btcjson.NewGetRawTransactionCmd("zz", nil), nil)
	requireQueryCode(t, err, btcjson.ErrRPCDecodeHexString)
}

func TestMempoolInfoSnapshot(t *testing.T) {
	// No descriptor list is needed even when the total exceeds 32 bits.
	pool := &mempool.MockTxMempool{}
	const size = int64(1<<32 + 42)
	pool.On("CountAndSize").Return(5000000, size).Once()
	s := &rpcServer{}
	s.cfg.TxMemPool = pool
	got, err := handleGetMempoolInfo(s, nil, nil)
	require.NoError(t, err)
	require.Equal(t, &btcjson.GetMempoolInfoResult{Size: 5000000, Bytes: size}, got)
	pool.AssertExpectations(t)
}
