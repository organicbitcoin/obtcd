// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func watchClient(t *testing.T) *wsClient {
	t.Helper()
	s := &rpcServer{cfg: rpcserverConfig{ChainParams: &chaincfg.ObtcRegTestParams}}
	s.ntfnMgr = newWsNotificationManager(s)
	s.ntfnMgr.queueNotification = make(chan interface{}, 16)
	return newNotificationClient(s)
}

func witnessWatch(t *testing.T, p *chaincfg.Params) btcutil.Address {
	t.Helper()
	addr, err := btcutil.NewAddressWitnessPubKeyHash(bytes.Repeat([]byte{0x42}, 20), p)
	require.NoError(t, err)
	return addr
}

func TestWSAddressValidationIsAtomic(t *testing.T) {
	good := witnessWatch(t, &chaincfg.ObtcRegTestParams)
	wrong := witnessWatch(t, &chaincfg.MainNetParams)
	first, err := btcutil.NewAddressPubKeyHash(good.ScriptAddress(), &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	for _, bad := range []string{"", "invalid", wrong.EncodeAddress()} {
		invalid := []string{good.EncodeAddress(), bad}
		t.Run("invalid-"+bad, func(t *testing.T) {
			for _, reload := range []bool{false, true} {
				c := watchClient(t)
				_, err := handleLoadTxFilter(c, btcjson.NewLoadTxFilterCmd(true, []string{first.EncodeAddress()}, nil))
				require.NoError(t, err)
				before := c.filterData
				op := btcjson.OutPoint{Hash: (chainhash.Hash{1}).String(), Index: 2}
				_, err = handleLoadTxFilter(c, btcjson.NewLoadTxFilterCmd(reload, invalid, []btcjson.OutPoint{op}))
				var rpcErr *btcjson.RPCError
				require.ErrorAs(t, err, &rpcErr)
				require.Equal(t, btcjson.ErrRPCInvalidAddressOrKey, rpcErr.Code)
				require.Same(t, before, c.filterData)
				require.True(t, before.existsAddress(first))
				require.False(t, before.existsAddress(good))
				require.Empty(t, before.unspent)
			}
		})
		t.Run("subscribe-"+bad, func(t *testing.T) {
			c := watchClient(t)
			var rpcErr *btcjson.RPCError
			_, err := handleNotifyReceived(c, btcjson.NewNotifyReceivedCmd(invalid))
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, btcjson.ErrRPCInvalidAddressOrKey, rpcErr.Code)
			_, err = handleStopNotifyReceived(c, btcjson.NewStopNotifyReceivedCmd(invalid))
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, btcjson.ErrRPCInvalidAddressOrKey, rpcErr.Code)
			require.Empty(t, c.server.ntfnMgr.queueNotification)
		})
		t.Run("rescan-"+bad, func(t *testing.T) {
			c, cmd := newRescanClient(t)
			cmd.Addresses = invalid
			end := c.server.cfg.Chain.BestSnapshot().Hash.String()
			cmd.EndBlock = &end
			_, err := handleRescan(c, cmd)
			var rpcErr *btcjson.RPCError
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, btcjson.ErrRPCInvalidAddressOrKey, rpcErr.Code)
			require.Empty(t, c.ntfnChan)
			require.Empty(t, c.server.ntfnMgr.queueNotification)
		})
	}
}

func TestWSAddressRegistrationUsesCanonicalKeys(t *testing.T) {
	c := watchClient(t)
	params := c.server.cfg.ChainParams
	bare := chaincfg.MainNetParams.GenesisBlock.Transactions[0].TxOut[0].PkScript
	_, pubs, _, err := txscript.ExtractPkScriptAddrs(bare, params)
	require.NoError(t, err)
	tap, err := btcutil.NewAddressTaproot(bytes.Repeat([]byte{2}, 32), params)
	require.NoError(t, err)
	sh, err := btcutil.NewAddressWitnessScriptHash(bytes.Repeat([]byte{3}, 32), params)
	require.NoError(t, err)
	for _, addr := range []btcutil.Address{witnessWatch(t, params), sh, tap, pubs[0]} {
		t.Run(addr.String(), func(t *testing.T) {
			input := strings.ToUpper(addr.String())
			original := []string{input, addr.String()}
			_, err := handleNotifyReceived(c, btcjson.NewNotifyReceivedCmd(original))
			require.NoError(t, err)
			require.Equal(t, []string{input, addr.String()}, original)
			events := c.server.ntfnMgr.queueNotification
			require.Len(t, events, 1)
			registration := (<-events).(*notificationRegisterAddr)
			require.Same(t, c, registration.wsc)
			require.Equal(t, []string{addr.EncodeAddress()}, registration.addrs)
			original[0] = "changed"
			require.Equal(t, addr.EncodeAddress(), registration.addrs[0])
			_, err = handleStopNotifyReceived(c, btcjson.NewStopNotifyReceivedCmd([]string{input, addr.EncodeAddress()}))
			require.NoError(t, err)
			require.Len(t, events, 1)
			stop := (<-events).(*notificationUnregisterAddr)
			require.Same(t, c, stop.wsc)
			require.Equal(t, addr.EncodeAddress(), stop.addr)
		})
	}
}

// Exact bare-key watches and watches for the corresponding payment
// address can coexist. Removing one must preserve the other.
func TestWSFilterAddressLifetimes(t *testing.T) {
	client := watchClient(t)
	params := client.server.cfg.ChainParams
	bare := chaincfg.MainNetParams.GenesisBlock.Transactions[0].TxOut[0].PkScript
	_, keys, _, err := txscript.ExtractPkScriptAddrs(bare, params)
	require.NoError(t, err)
	full := keys[0].(*btcutil.AddressPubKey)
	short, err := btcutil.NewAddressPubKey(full.ScriptAddress(), params)
	require.NoError(t, err)
	short.SetFormat(btcutil.PKFCompressed)
	script, err := btcutil.NewAddressScriptHash([]byte{txscript.OP_TRUE}, params)
	require.NoError(t, err)
	witness := witnessWatch(t, params)
	watched := []string{full.String(), short.String(), script.String(), witness.String()}
	op := wire.OutPoint{Hash: chainhash.Hash{10}, Index: 3}
	points := []btcjson.OutPoint{{Hash: op.Hash.String(), Index: op.Index}}
	_, err = handleLoadTxFilter(client, btcjson.NewLoadTxFilterCmd(true, watched, points))
	require.NoError(t, err)
	filter := client.filterData
	for _, addr := range []btcutil.Address{short, full, script, witness} {
		require.True(t, filter.existsAddress(addr))
	}
	for _, key := range []*btcutil.AddressPubKey{full, short} {
		hash := key.AddressPubKeyHash()
		require.False(t, filter.existsAddress(hash))
		_, err := handleLoadTxFilter(client, btcjson.NewLoadTxFilterCmd(false, []string{hash.String()}, nil))
		require.NoError(t, err)
		filter.removeAddressStr(key.String(), params)
		require.True(t, filter.existsAddress(key))
		require.True(t, filter.existsAddress(hash))
		filter.removeAddressStr(hash.String(), params)
		require.False(t, filter.existsAddress(key))
		require.False(t, filter.existsAddress(hash))
	}
	filter.removeAddressStr(script.String(), params)
	filter.removeAddressStr(strings.ToUpper(witness.String()), params)
	require.False(t, filter.existsAddress(script))
	require.False(t, filter.existsAddress(witness))
	require.True(t, filter.existsUnspentOutPoint(&op))
	filter.removeUnspentOutPoint(&op)
	require.False(t, filter.existsUnspentOutPoint(&op))
	_, err = handleLoadTxFilter(client, btcjson.NewLoadTxFilterCmd(true, watched, points))
	require.NoError(t, err)
	require.NotSame(t, filter, client.filterData)
	require.True(t, client.filterData.existsUnspentOutPoint(&op))
	require.Empty(t, filter.unspent)
}

func TestWSRescanWatchHandoff(t *testing.T) {
	for _, kind := range []string{"witness", "pubkey", "pubkey hash"} {
		t.Run(kind, func(t *testing.T) {
			c, cmd := newRescanClient(t)
			s := c.server
			addr := witnessWatch(t, s.cfg.ChainParams)
			script, err := txscript.PayToAddrScript(addr)
			require.NoError(t, err)
			if kind != "witness" {
				script = chaincfg.MainNetParams.GenesisBlock.Transactions[0].TxOut[0].PkScript
				_, keys, _, err := txscript.ExtractPkScriptAddrs(script, s.cfg.ChainParams)
				require.NoError(t, err)
				addr = keys[0]
				if kind == "pubkey hash" {
					addr = keys[0].(*btcutil.AddressPubKey).AddressPubKeyHash()
				}
			}
			text := addr.String()
			if kind != "pubkey hash" {
				text = strings.ToUpper(text)
			}
			cmd.Addresses = []string{text}
			tpl, err := s.cfg.Generator.NewBlockTemplate(nil)
			require.NoError(t, err)
			block := tpl.Block
			coinbase := block.Transactions[0]
			coinbase.TxOut[0].PkScript = script
			block.Header.MerkleRoot = coinbase.TxHash()
			main, orphan, err := s.cfg.Chain.ProcessBlock(btcutil.NewBlock(block), blockchain.BFNoPoWCheck)
			require.NoError(t, err)
			require.True(t, main)
			require.False(t, orphan)
			checkRescanPauses(t, c, 1, nil)
			_, err = handleRescan(c, cmd)
			require.NoError(t, err)
			require.Equal(t, []string{text}, cmd.Addresses)
			require.Len(t, c.ntfnChan, 2)
			recv := nextRescanNotification(t, c).(*btcjson.RecvTxNtfn)
			require.Equal(t, txHexString(coinbase), recv.HexTx)
			require.Equal(t, block.BlockHash().String(), recv.Block.Hash)
			require.IsType(t, &btcjson.RescanFinishedNtfn{}, nextRescanNotification(t, c))
			events := s.ntfnMgr.queueNotification
			require.Len(t, events, 2)
			spends := (<-events).(*notificationRegisterSpent)
			addrs := (<-events).(*notificationRegisterAddr)
			require.Equal(t, []*wire.OutPoint{{Hash: coinbase.TxHash()}}, spends.ops)
			require.Equal(t, []string{addr.EncodeAddress()}, addrs.addrs)
		})
	}
}

func TestWSCommandSubscriptions(t *testing.T) {
	s, _ := newMempoolRPC(t, 2)
	m := newWsNotificationManager(s)
	s.ntfnMgr = m
	a, b := newNotificationClient(s), newNotificationClient(s)
	a.sessionID = 1234
	session, err := handleSession(a, btcjson.NewSessionCmd())
	require.NoError(t, err)
	require.Equal(t, &btcjson.SessionResult{SessionID: a.sessionID}, session)
	addr := witnessWatch(t, s.cfg.ChainParams)
	lower := addr.EncodeAddress()
	upper := strings.ToUpper(lower)
	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	msg := wire.NewMsgTx(1)
	msg.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{8}}, nil, nil))
	msg.AddTxOut(wire.NewTxOut(42, script))
	msg.AddTxOut(wire.NewTxOut(43, script))
	tx := btcutil.NewTx(msg)
	op := btcjson.OutPoint{Hash: tx.Hash().String()}
	spend := wire.NewMsgTx(1)
	for i := range 2 {
		point := wire.OutPoint{Hash: *tx.Hash(), Index: uint32(i)}
		spend.AddTxIn(wire.NewTxIn(&point, nil, nil))
	}
	spend.AddTxOut(wire.NewTxOut(80, []byte{txscript.OP_TRUE}))
	spent := btcutil.NewTx(spend)
	block := btcutil.NewBlock(&wire.MsgBlock{Transactions: []*wire.MsgTx{spend}})
	block.SetHeight(101)
	m.Start()
	// A rejected registration is an ordered queue barrier. No sleeps or
	// concurrent reads of a client's subscription maps are needed.
	flush := func() { m.AddClient(newNotificationClient(s), 0) }
	defer func() { m.RemoveClient(a); m.RemoveClient(b); flush(); m.Shutdown(); m.WaitForShutdown() }()
	require.True(t, m.AddClient(a, 2))
	require.True(t, m.AddClient(b, 2))
	for _, c := range []*wsClient{a, b} {
		_, err := handleNotifyReceived(c, btcjson.NewNotifyReceivedCmd([]string{upper, lower}))
		require.NoError(t, err)
	}
	_, err = handleStopNotifyReceived(a, btcjson.NewStopNotifyReceivedCmd([]string{lower}))
	require.NoError(t, err)
	m.NotifyMempoolTx(tx, true)
	flush()
	require.Empty(t, a.addrRequests)
	require.Empty(t, a.ntfnChan)
	require.Len(t, b.addrRequests, 1)
	require.Len(t, b.spentRequests, 2)
	require.Equal(t, btcjson.NewRecvTxNtfn(txHexString(msg), nil), nextRescanNotification(t, b))
	require.Empty(t, b.ntfnChan)

	// Cancelling receipts keeps watches on outputs already received.
	_, err = handleStopNotifyReceived(b, btcjson.NewStopNotifyReceivedCmd([]string{upper}))
	require.NoError(t, err)
	_, err = handleNotifySpent(a, btcjson.NewNotifySpentCmd([]btcjson.OutPoint{op}))
	require.NoError(t, err)
	_, err = handleStopNotifySpent(a, btcjson.NewStopNotifySpentCmd([]btcjson.OutPoint{op}))
	require.NoError(t, err)
	m.NotifyMempoolTx(tx, true)
	m.NotifyMempoolTx(spent, true)
	flush()
	require.Empty(t, a.spentRequests)
	require.Empty(t, a.ntfnChan)
	require.Empty(t, b.addrRequests)
	require.Equal(t, btcjson.NewRedeemingTxNtfn(txHexString(spend), nil), nextRescanNotification(t, b))
	require.Empty(t, b.ntfnChan)
	require.Len(t, b.spentRequests, 2)

	_, err = handleNotifyBlocks(a, btcjson.NewNotifyBlocksCmd())
	require.NoError(t, err)
	_, err = handleNotifyBlocks(b, btcjson.NewNotifyBlocksCmd())
	require.NoError(t, err)
	_, err = handleStopNotifyBlocks(b, btcjson.NewStopNotifyBlocksCmd())
	require.NoError(t, err)
	m.NotifyBlockConnected(block)
	m.NotifyBlockDisconnected(block)
	flush()
	require.Empty(t, b.spentRequests)
	require.Equal(t, btcjson.NewRedeemingTxNtfn(txHexString(spend), blockDetails(block, 0)), nextRescanNotification(t, b))
	require.Empty(t, b.ntfnChan)
	require.Equal(t, btcjson.NewBlockConnectedNtfn(block.Hash().String(), 101, block.MsgBlock().Header.Timestamp.Unix()), nextRescanNotification(t, a))
	require.IsType(t, &btcjson.FilteredBlockConnectedNtfn{}, nextRescanNotification(t, a))
	require.IsType(t, &btcjson.BlockDisconnectedNtfn{}, nextRescanNotification(t, a))
	require.IsType(t, &btcjson.FilteredBlockDisconnectedNtfn{}, nextRescanNotification(t, a))
	require.Empty(t, a.ntfnChan)

	_, err = handleNotifyNewTransactions(a, btcjson.NewNotifyNewTransactionsCmd(nil))
	require.NoError(t, err)
	m.NotifyMempoolTx(tx, true)
	_, err = handleStopNotifyNewTransactions(a, btcjson.NewStopNotifyNewTransactionsCmd())
	require.NoError(t, err)
	m.NotifyMempoolTx(tx, true)
	flush()
	require.Equal(t, btcjson.NewTxAcceptedNtfn(tx.Hash().String(), btcutil.Amount(85).ToBTC()), nextRescanNotification(t, a))
	require.Empty(t, a.ntfnChan)

	_, err = handleNotifyReceived(a, btcjson.NewNotifyReceivedCmd([]string{upper}))
	require.NoError(t, err)
	_, err = handleNotifySpent(a, btcjson.NewNotifySpentCmd([]btcjson.OutPoint{op}))
	require.NoError(t, err)
	m.RemoveClient(a)
	m.NotifyMempoolTx(spent, true)
	m.NotifyMempoolTx(tx, true)
	m.NotifyBlockConnected(block)
	flush()
	require.Equal(t, 1, m.NumClients())
	require.Empty(t, a.ntfnChan)
	require.Empty(t, a.addrRequests)
	require.Empty(t, a.spentRequests)
	require.Empty(t, b.ntfnChan)
}
