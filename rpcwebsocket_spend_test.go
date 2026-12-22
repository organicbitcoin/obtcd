// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"encoding/hex"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestWebsocketSpendRegistration(t *testing.T) {
	s, pool := newMempoolRPC(t, 3)
	m := newWsNotificationManager(s)
	mined, err := s.cfg.Chain.BlockByHeight(1)
	require.NoError(t, err)
	first := wire.OutPoint{Hash: *mined.Transactions()[0].Hash()}
	second := wire.OutPoint{Hash: first.Hash, Index: 1}
	msg := wire.NewMsgTx(1)
	msg.AddTxIn(wire.NewTxIn(&first, nil, nil))
	msg.AddTxIn(wire.NewTxIn(&second, nil, nil))
	msg.AddTxOut(wire.NewTxOut(1500, []byte{txscript.OP_TRUE}))
	tx := btcutil.NewTx(msg)
	_, err = pool.ProcessTransaction(tx, false, false, 0)
	require.NoError(t, err)

	// A second subscriber joining later must not replay the same mempool
	// spend to previous subscribers. Multiple inputs produce one event.
	a, b := newNotificationClient(s), newNotificationClient(s)
	watches := make(map[wire.OutPoint]map[chan struct{}]*wsClient)
	unconfirmed := btcjson.NewRedeemingTxNtfn(txHexString(msg), nil)
	m.addSpentRequests(watches, a, []*wire.OutPoint{&first, &second})
	require.Equal(t, unconfirmed, nextRescanNotification(t, a))
	require.Empty(t, a.ntfnChan)
	m.addSpentRequests(watches, b, []*wire.OutPoint{&second})
	require.Equal(t, unconfirmed, nextRescanNotification(t, b))
	require.Empty(t, a.ntfnChan)
	require.Empty(t, b.ntfnChan)
	require.Len(t, watches[first], 1)
	require.Len(t, watches[second], 2)

	// Confirmation notifies both clients once and removes every watch.
	block := btcutil.NewBlock(&wire.MsgBlock{Transactions: []*wire.MsgTx{msg}})
	block.SetHeight(s.cfg.Chain.BestSnapshot().Height + 1)
	m.notifyForTx(watches, nil, block.Transactions()[0], block)
	for _, c := range []*wsClient{a, b} {
		require.Equal(t, btcjson.NewRedeemingTxNtfn(txHexString(msg), blockDetails(block, 0)),
			nextRescanNotification(t, c))
		require.Empty(t, c.spentRequests)
		require.Empty(t, c.ntfnChan)
	}
	require.Empty(t, watches)
	m.notifyForTx(watches, nil, tx, nil)
	require.Empty(t, a.ntfnChan)
	require.Empty(t, b.ntfnChan)
}

func TestWebsocketFilteredNotifications(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	s := &rpcServer{cfg: rpcserverConfig{ChainParams: params}}
	m := newWsNotificationManager(s)
	pk := chaincfg.MainNetParams.GenesisBlock.Transactions[0].TxOut[0].PkScript
	_, keys, _, err := txscript.ExtractPkScriptAddrs(pk, params)
	require.NoError(t, err)
	pub := keys[0].(*btcutil.AddressPubKey)
	pkh := pub.AddressPubKeyHash()
	sh, err := btcutil.NewAddressScriptHashFromHash(pkh.ScriptAddress(), params)
	require.NoError(t, err)
	wpkh, err := btcutil.NewAddressWitnessPubKeyHash(pkh.ScriptAddress(), params)
	require.NoError(t, err)
	program := bytes.Repeat([]byte{0x42}, 32)
	wsh, err := btcutil.NewAddressWitnessScriptHash(program, params)
	require.NoError(t, err)
	tr, err := btcutil.NewAddressTaproot(program, params)
	require.NoError(t, err)
	queries := []btcutil.Address{pkh, sh, wpkh, wsh, tr}
	clients := make(map[chan struct{}]*wsClient)
	unfiltered := newNotificationClient(s)
	clients[unfiltered.quit] = unfiltered
	expected := make(map[*wsClient][]string)
	var txs []*wire.MsgTx
	for i, addr := range queries {
		c := newNotificationClient(s)
		clients[c.quit] = c
		_, err := handleLoadTxFilter(c, btcjson.NewLoadTxFilterCmd(true, []string{addr.EncodeAddress()}, nil))
		require.NoError(t, err)
		script, err := txscript.PayToAddrScript(addr)
		require.NoError(t, err)
		parent := wire.NewMsgTx(1)
		input := wire.OutPoint{Hash: chainhash.Hash{byte(i + 1)}}
		parent.AddTxIn(wire.NewTxIn(&input, nil, nil))
		parent.AddTxOut(wire.NewTxOut(2000, script))
		if i == 0 {
			script = pk
		} // A bare public key matches its hash.
		parent.AddTxOut(wire.NewTxOut(2000, script))
		child := wire.NewMsgTx(1)
		for n := range 2 {
			op := wire.OutPoint{Hash: parent.TxHash(), Index: uint32(n)}
			child.AddTxIn(wire.NewTxIn(&op, nil, nil))
		}
		child.AddTxOut(wire.NewTxOut(3000, []byte{txscript.OP_TRUE}))
		txs = append(txs, parent, child)
		expected[c] = []string{txHexString(parent), txHexString(child)}
	}

	block := btcutil.NewBlock(&wire.MsgBlock{Header: wire.BlockHeader{Timestamp: time.Unix(12345, 0)}, Transactions: txs})
	block.SetHeight(8)
	var header bytes.Buffer
	require.NoError(t, block.MsgBlock().Header.Serialize(&header))
	encoded := hex.EncodeToString(header.Bytes())
	for _, tx := range block.Transactions() {
		m.notifyRelevantTxAccepted(tx, clients)
	}
	m.notifyFilteredBlockConnected(clients, block)
	m.notifyFilteredBlockDisconnected(clients, block)
	m.notifyFilteredBlockConnected(clients, block)
	for _, c := range clients {
		for _, tx := range expected[c] {
			require.Equal(t, btcjson.NewRelevantTxAcceptedNtfn(tx), nextRescanNotification(t, c))
		}
		connected := btcjson.NewFilteredBlockConnectedNtfn(8, encoded, expected[c])
		require.Equal(t, connected, nextRescanNotification(t, c))
		require.Equal(t, btcjson.NewFilteredBlockDisconnectedNtfn(8, encoded), nextRescanNotification(t, c))
		require.Equal(t, connected, nextRescanNotification(t, c))
		require.Empty(t, c.ntfnChan)
		if c != unfiltered {
			require.Len(t, c.filterData.unspent, 2)
		}
	}
}

// One pending child spends both outputs paying the same watched address.
// The client should learn about the parent before the matching spend.
func TestWebsocketWatchedOutputs(t *testing.T) {
	s, pool := newMempoolRPC(t, 2)
	m := newWsNotificationManager(s)
	mined, err := s.cfg.Chain.BlockByHeight(1)
	require.NoError(t, err)
	redeem := []byte{txscript.OP_TRUE}
	addr, err := btcutil.NewAddressScriptHash(redeem, s.cfg.ChainParams)
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	unlock, err := txscript.NewScriptBuilder().AddData(redeem).Script()
	require.NoError(t, err)
	msg := wire.NewMsgTx(1)
	msg.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: *mined.Transactions()[0].Hash()}, nil, nil))
	msg.AddTxOut(wire.NewTxOut(400, script))
	msg.AddTxOut(wire.NewTxOut(400, script))
	parent := btcutil.NewTx(msg)
	_, err = pool.ProcessTransaction(parent, false, false, 0)
	require.NoError(t, err)
	child := wire.NewMsgTx(1)
	for i := range 2 {
		op := wire.OutPoint{Hash: *parent.Hash(), Index: uint32(i)}
		child.AddTxIn(wire.NewTxIn(&op, unlock, nil))
	}
	child.AddTxOut(wire.NewTxOut(650, redeem))
	_, err = pool.ProcessTransaction(btcutil.NewTx(child), false, false, 0)
	require.NoError(t, err)

	c := newNotificationClient(s)
	addresses := make(map[string]map[chan struct{}]*wsClient)
	watches := make(map[wire.OutPoint]map[chan struct{}]*wsClient)
	m.addAddrRequests(addresses, c, []string{addr.EncodeAddress()})
	m.notifyForTx(watches, addresses, parent, nil)
	require.Len(t, c.spentRequests, 2)
	require.Len(t, watches, 2)
	require.Len(t, c.ntfnChan, 2)
	require.Equal(t, btcjson.NewRecvTxNtfn(txHexString(msg), nil), nextRescanNotification(t, c))
	require.Equal(t, btcjson.NewRedeemingTxNtfn(txHexString(child), nil), nextRescanNotification(t, c))
	m.removeAddrRequest(addresses, c, addr.EncodeAddress())
	require.Empty(t, addresses)
	m.notifyForTx(watches, addresses, parent, nil)
	require.Empty(t, c.ntfnChan)
}

// Match two inputs, two payments and a same-block spend. The client gets
// one event per direction per transaction, and only live watches survive
// the handoff from the historical scan.
func TestRescanSpendAndReceiveOrdering(t *testing.T) {
	c := watchClient(t)
	redeem := []byte{txscript.OP_TRUE}
	addr, err := btcutil.NewAddressScriptHash(redeem, c.server.cfg.ChainParams)
	require.NoError(t, err)
	payment, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	unlock, err := txscript.NewScriptBuilder().AddData(redeem).Script()
	require.NoError(t, err)
	first := wire.OutPoint{Hash: chainhash.Hash{1}}
	second := wire.OutPoint{Hash: chainhash.Hash{2}}
	other := wire.OutPoint{Hash: chainhash.Hash{3}}
	parent := wire.NewMsgTx(1)
	parent.AddTxIn(wire.NewTxIn(&first, unlock, nil))
	parent.AddTxIn(wire.NewTxIn(&second, unlock, nil))
	parent.AddTxOut(wire.NewTxOut(200, payment))
	parent.AddTxOut(wire.NewTxOut(300, payment))
	child := wire.NewMsgTx(1)
	child.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: parent.TxHash()}, unlock, nil))
	child.AddTxOut(wire.NewTxOut(150, redeem))
	block := btcutil.NewBlock(&wire.MsgBlock{
		Header:       wire.BlockHeader{Timestamp: time.Unix(12345, 0)},
		Transactions: []*wire.MsgTx{parent, child},
	})
	block.SetHeight(42)
	for _, mode := range []string{"address", "address and inputs", "inputs"} {
		t.Run(mode, func(t *testing.T) {
			keys := &rescanKeys{
				addrs:   make(map[string]struct{}),
				unspent: map[wire.OutPoint]struct{}{other: {}},
			}
			if mode != "inputs" {
				keys.addrs[addr.EncodeAddress()] = struct{}{}
			}
			if mode != "address" {
				keys.unspent[first] = struct{}{}
				keys.unspent[second] = struct{}{}
			}
			rescanBlock(c, keys, block)
			require.Equal(t, btcjson.NewRedeemingTxNtfn(txHexString(parent), blockDetails(block, 0)),
				nextRescanNotification(t, c))
			want := map[wire.OutPoint]struct{}{other: {}}
			if mode != "inputs" {
				require.Equal(t, btcjson.NewRecvTxNtfn(txHexString(parent), blockDetails(block, 0)),
					nextRescanNotification(t, c))
				require.Equal(t, btcjson.NewRedeemingTxNtfn(txHexString(child), blockDetails(block, 1)),
					nextRescanNotification(t, c))
				want[wire.OutPoint{Hash: parent.TxHash(), Index: 1}] = struct{}{}
			}
			require.Empty(t, c.ntfnChan)
			require.Equal(t, want, keys.unspent)
			follow := keys.unspentSlice()
			for _, op := range follow {
				require.Contains(t, want, *op)
				*op = wire.OutPoint{}
			}
			require.Equal(t, want, keys.unspent)
		})
	}
}
