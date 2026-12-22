// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type fixedGBTClock struct {
	blockchain.MedianTimeSource
	now time.Time
}

func (c fixedGBTClock) AdjustedTime() time.Time { return c.now }

func TestGBTClockBoundary(t *testing.T) {
	s := newPreviewRPC(t, 1, 0)
	now := s.cfg.TimeSource.AdjustedTime()
	state := newGbtWorkState(fixedGBTClock{s.cfg.TimeSource, now})
	state.Lock()
	defer state.Unlock()
	require.NoError(t, state.updateBlockTemplate(s, true))
	header := &state.template.Block.Header
	limit := now.Add(time.Second * blockchain.MaxTimeOffsetSeconds)
	header.Timestamp = limit
	reply, err := state.blockTemplateResult(true, nil)
	require.NoError(t, err)
	require.Equal(t, limit.Unix(), reply.CurTime)
	require.Equal(t, reply.CurTime, reply.MaxTime)

	// Report the time of the cached work when the node clock moves back.
	header.Timestamp = limit.Add(time.Second)
	reply, err = state.blockTemplateResult(true, nil)
	require.Nil(t, reply)
	requireQueryCode(t, err, btcjson.ErrRPCOutOfRange)
	require.ErrorContains(t, err, header.Timestamp.String())
	require.ErrorContains(t, err, limit.String())
}

// A child spends three outputs from two parents. A miner must be able to
// reconstruct the block from the returned transactions and dependency list.
func TestGBTParentDependencies(t *testing.T) {
	s, pool := newMempoolRPC(t, 3)
	block, err := s.cfg.Chain.BlockByHeight(1)
	require.NoError(t, err)
	add := func(value int64, inputs ...wire.OutPoint) *btcutil.Tx {
		t.Helper()
		msg := wire.NewMsgTx(1)
		for i := range inputs {
			msg.AddTxIn(wire.NewTxIn(&inputs[i], nil, nil))
		}
		for i := 0; i < 2; i++ {
			msg.AddTxOut(wire.NewTxOut(value, []byte{txscript.OP_TRUE}))
		}
		tx := btcutil.NewTx(msg)
		accepted, err := pool.ProcessTransaction(tx, false, false, 0)
		require.NoError(t, err)
		require.Len(t, accepted, 1)
		return tx
	}
	coinbase := *block.Transactions()[0].Hash()
	left := add(350, wire.OutPoint{Hash: coinbase})
	right := add(300, wire.OutPoint{Hash: coinbase, Index: 1})
	child := add(400, wire.OutPoint{Hash: *left.Hash(), Index: 1},
		wire.OutPoint{Hash: *right.Hash()}, wire.OutPoint{Hash: *left.Hash()})
	require.Equal(t, []string{left.Hash().String(), right.Hash().String()},
		pool.RawMempoolVerbose()[child.Hash().String()].Depends)

	g := mining.NewBlkTmplGenerator(&mining.Policy{BlockMaxWeight: defaultBlockMaxWeight},
		s.cfg.ChainParams, pool, s.cfg.Chain, s.cfg.TimeSource,
		txscript.NewSigCache(100), txscript.NewHashCache(100))
	g.SetExpiryCommitmentSource(s.cfg.ExpiryIndex)
	g.SetREAPIndex(s.cfg.ExpiryIndex)
	s.cfg.Generator = g
	state := newGbtWorkState(s.cfg.TimeSource)
	state.Lock()
	defer state.Unlock()
	require.NoError(t, state.updateBlockTemplate(s, true))
	reply, err := state.blockTemplateResult(true, nil)
	require.NoError(t, err)
	require.Len(t, reply.Transactions, 3)
	txs := reply.Transactions
	require.ElementsMatch(t, []string{left.Hash().String(), right.Hash().String()},
		[]string{txs[0].TxID, txs[1].TxID})
	require.Equal(t, child.Hash().String(), txs[2].TxID)
	require.Equal(t, []int64{}, txs[0].Depends)
	require.Equal(t, []int64{}, txs[1].Depends)
	require.Equal(t, []int64{1, 2}, txs[2].Depends)
	require.EqualValues(t, 900, txs[0].Fee+txs[1].Fee+txs[2].Fee)
	recreated := state.template.Block.Copy()
	recreated.Transactions = recreated.Transactions[:1]
	for _, entry := range txs {
		raw, err := hex.DecodeString(entry.Data)
		require.NoError(t, err)
		tx, err := decodeRPCTransaction(raw)
		require.NoError(t, err)
		require.Equal(t, entry.TxID, tx.Hash().String())
		require.Equal(t, entry.Hash, tx.MsgTx().WitnessHash().String())
		require.Equal(t, entry.Weight, blockchain.GetTransactionWeight(tx))
		recreated.AddTransaction(tx.MsgTx())
	}
	require.Nil(t, proposeExpiryBlock(t, s, recreated))
	processExpiryBlock(t, s, recreated, true)
}

func templateScript(t *testing.T, reply *btcjson.GetBlockTemplateResult) []byte {
	t.Helper()
	raw, err := json.Marshal(reply)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fields))
	data, ok := fields["default_expiry_commitment"]
	if !ok {
		return nil
	}
	var script string
	require.NoError(t, json.Unmarshal(data, &script))
	decoded, err := hex.DecodeString(script)
	require.NoError(t, err)
	require.Len(t, decoded, expiryindex.ExpiryCommitmentScriptLen)
	return decoded
}

// A custom coinbase needs the exact script pinned to this template, even
// when the optional monitoring RPCs have not been enabled.
func TestGBTValueCommitmentAtActivation(t *testing.T) {
	s := newPreviewRPC(t, 108, 0)
	s.cfg.ExpiryIndex = nil
	state := newGbtWorkState(s.cfg.TimeSource)
	state.Lock()
	defer state.Unlock()
	for height := int64(109); height <= 111; height++ {
		require.NoError(t, state.updateBlockTemplate(s, true))
		reply, err := state.blockTemplateResult(true, nil)
		require.NoError(t, err)
		require.Equal(t, height, reply.Height)
		script := templateScript(t, reply)
		if height == 109 {
			require.Nil(t, script)
		} else {
			require.NotNil(t, script)
		}
		msg := state.template.Block.Copy()
		cb := msg.Transactions[0]
		cb.TxOut = []*wire.TxOut{wire.NewTxOut(*reply.CoinbaseValue, []byte{txscript.OP_TRUE, txscript.OP_TRUE})}
		if script != nil {
			cb.AddTxOut(wire.NewTxOut(0, script))
		}
		require.Nil(t, proposeExpiryBlock(t, s, msg))
		processExpiryBlock(t, s, msg, true)
	}
}

func newLimitedGBTServer(t *testing.T) (*rpcServer, uint32) {
	t.Helper()
	s := newPreviewRPC(t, 144, 200)
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), s.cfg.ChainParams)
	require.NoError(t, err)
	saved := cfg
	t.Cleanup(func() { cfg = saved })
	cfg = &config{ObtcRegTest: true, miningAddrs: []btcutil.Address{addr}}
	// Leave room for the original minimal-payout block but not a direct
	// in-place change to a P2PKH payout.
	full, err := s.cfg.Generator.NewBlockTemplate(nil)
	require.NoError(t, err)
	limit := uint32(blockchain.GetBlockWeight(btcutil.NewBlock(full.Block))) + 33
	g := mining.NewBlkTmplGenerator(&mining.Policy{BlockMaxWeight: limit},
		s.cfg.ChainParams, emptyRPCTxSource{}, s.cfg.Chain, s.cfg.TimeSource,
		txscript.NewSigCache(1000), txscript.NewHashCache(1000))
	g.SetExpiryCommitmentSource(s.cfg.ExpiryIndex)
	g.SetREAPIndex(s.cfg.ExpiryIndex)
	s.cfg.Generator = g
	return s, limit
}

func TestGBTCachedPayoutRebuild(t *testing.T) {
	s, limit := newLimitedGBTServer(t)
	state := newGbtWorkState(s.cfg.TimeSource)
	state.Lock()
	defer state.Unlock()
	require.NoError(t, state.updateBlockTemplate(s, true))
	first := state.template
	require.False(t, first.ValidPayAddress)
	firstHash := first.Block.BlockHash()
	require.NoError(t, state.updateBlockTemplate(s, false))
	result, err := state.blockTemplateResult(false, nil)
	require.NoError(t, err)
	require.NotNil(t, result.CoinbaseTxn)
	got := state.template.Block
	require.Less(t, uint32(blockchain.GetBlockWeight(btcutil.NewBlock(got))), limit)
	require.Equal(t, firstHash, first.Block.BlockHash())
	cb := btcutil.NewTx(got.Transactions[0])
	require.EqualValues(t, blockchain.CountSigOps(cb)*blockchain.WitnessScaleFactor, result.CoinbaseTxn.SigOps)
	require.Equal(t, blockchain.GetTransactionWeight(cb), result.CoinbaseTxn.Weight)
	require.Equal(t, cb.Hash().String(), result.CoinbaseTxn.TxID)
	require.Equal(t, templateScript(t, result), cb.MsgTx().TxOut[len(cb.MsgTx().TxOut)-1].PkScript)
	require.Nil(t, proposeExpiryBlock(t, s, got.Copy()))
	require.NoError(t, state.updateBlockTemplate(s, true))
	require.False(t, state.template.ValidPayAddress)
	require.Len(t, state.template.Block.Transactions[1].TxIn, 200)
}

type currentGBTChain struct{ rpcserverSyncManager }

func (currentGBTChain) IsCurrent() bool { return true }

func TestGBTIndependentPayoutModes(t *testing.T) {
	s, _ := newLimitedGBTServer(t)
	s.cfg.SyncMgr = currentGBTChain{}
	s.gbtValueState = newGbtWorkState(s.cfg.TimeSource)
	s.gbtTxnState = newGbtWorkState(s.cfg.TimeSource)

	// A closed client prevents a broken long poll from hanging the test.
	closed := make(chan struct{})
	close(closed)
	request := func(mode, id string, count int) *btcjson.GetBlockTemplateResult {
		t.Helper()
		result, err := handleGetBlockTemplateRequest(s, &btcjson.TemplateRequest{
			Capabilities: []string{mode}, LongPollID: id,
		}, closed)
		require.NoError(t, err)
		reply := result.(*btcjson.GetBlockTemplateResult)
		require.Len(t, reply.Transactions, 1)
		raw, err := hex.DecodeString(reply.Transactions[0].Data)
		require.NoError(t, err)
		var tx wire.MsgTx
		require.NoError(t, tx.Deserialize(bytes.NewReader(raw)))
		require.Len(t, tx.TxIn, count)
		return reply
	}
	value := request("coinbasevalue", "", 200)
	full := request("coinbasetxn", value.LongPollID, 199)
	require.NotEqual(t, value.LongPollID, full.LongPollID)
	again := request("coinbasevalue", full.LongPollID, 200)
	require.Equal(t, value.CoinbaseValue, again.CoinbaseValue)
	require.Equal(t, value.LongPollID, again.LongPollID)
	require.Equal(t, full.LongPollID, request("coinbasetxn", "", 199).LongPollID)

	// The same-mode IDs should still wait. Both sets of waiters must be
	// notified when the tip changes.
	var waiters []chan struct{}
	for _, mode := range []bool{true, false} {
		state := s.templateState(mode)
		id := value.LongPollID
		if !mode {
			id = full.LongPollID
		}
		_, err := handleGetBlockTemplateLongPoll(s, id, mode, closed)
		require.ErrorIs(t, err, ErrClientQuit)
		state.Lock()
		ch := state.notifyMap[*state.prevHash][state.lastGenerated.UnixNano()]
		state.Unlock()
		require.NotNil(t, ch)
		waiters = append(waiters, ch)
	}
	s.ntfnMgr = newWsNotificationManager(s)
	s.ntfnMgr.Shutdown()
	s.cfg.Chain.Subscribe(s.handleBlockchainNotification)
	processExpiryBlock(t, s, s.gbtValueState.template.Block.Copy(), true)
	for _, ch := range waiters {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("tip change did not notify both payout modes")
		}
	}
}

func TestGBTLongPollManualTipChanges(t *testing.T) {
	fixture, _ := newLimitedGBTServer(t)
	s, err := newRPCServer(&fixture.cfg)
	require.NoError(t, err)
	// No websocket clients participate in this test.
	s.ntfnMgr.Shutdown()
	chain := s.cfg.Chain
	oldTip := chain.BestSnapshot().Hash
	msg := extendExpiryBranch(t, s, 9)
	tip := msg.BlockHash()

	watch := func(value bool) <-chan struct{} {
		t.Helper()
		state := s.templateState(value)
		state.Lock()
		defer state.Unlock()
		require.NoError(t, state.updateBlockTemplate(s, value))
		return state.templateUpdateChan(state.prevHash, state.lastGenerated.UnixNano())
	}
	for _, step := range []struct {
		name   string
		change func() error
		parent string
	}{
		{"disconnect", func() error { return chain.InvalidateBlock(&tip) }, oldTip.String()},
		{"reconnect", func() error { return chain.ReconsiderBlock(&tip) }, tip.String()},
	} {
		t.Run(step.name, func(t *testing.T) {
			waiters := []<-chan struct{}{watch(true), watch(false)}
			// A delayed callback for a previous tip must leave fresh work alone.
			for i, value := range []bool{true, false} {
				s.templateState(value).notifyTipChanged(chain)
				select {
				case <-waiters[i]:
					t.Fatal("current template was retired")
				default:
				}
			}
			require.NoError(t, step.change())
			require.Equal(t, step.parent, chain.BestSnapshot().Hash.String())
			for _, ch := range waiters {
				select {
				case <-ch:
				case <-time.After(5 * time.Second):
					t.Fatal("tip change left a stale long poll waiting")
				}
			}
		})
	}
}

func TestGBTCoinbaseWitnessMetadata(t *testing.T) {
	s := newPreviewRPC(t, 109, 0)
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), s.cfg.ChainParams)
	require.NoError(t, err)
	tmpl, err := s.cfg.Generator.NewBlockTemplate(addr)
	require.NoError(t, err)
	cb := btcutil.NewTx(tmpl.Block.Transactions[0])
	tmpl.WitnessCommitment = mining.AddWitnessCommitment(cb, []*btcutil.Tx{cb})
	state := newGbtWorkState(s.cfg.TimeSource)
	state.template = tmpl
	state.prevHash = &tmpl.Block.Header.PrevBlock
	state.lastGenerated = time.Now()
	state.Lock()
	defer state.Unlock()
	reply, err := state.blockTemplateResult(false, nil)
	require.NoError(t, err)
	raw, err := hex.DecodeString(reply.CoinbaseTxn.Data)
	require.NoError(t, err)
	var decoded wire.MsgTx
	require.NoError(t, decoded.Deserialize(bytes.NewReader(raw)))
	require.NotEqual(t, decoded.TxHash(), decoded.WitnessHash())
	require.Equal(t, decoded.TxHash().String(), reply.CoinbaseTxn.TxID)
	require.Equal(t, decoded.WitnessHash().String(), reply.CoinbaseTxn.Hash)
	require.Equal(t, blockchain.GetTransactionWeight(btcutil.NewTx(&decoded)), reply.CoinbaseTxn.Weight)
	require.Equal(t, decoded.TxOut[1].PkScript, templateScript(t, reply))
}
