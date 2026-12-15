// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func sigOpFixture(t *testing.T) (*btcutil.Tx, *UtxoViewpoint) {
	t.Helper()
	view := NewUtxoViewpoint()
	msg := wire.NewMsgTx(1)
	redeem := []byte{txscript.OP_CHECKSIG}
	p2sh, err := txscript.NewScriptBuilder().AddOp(txscript.OP_HASH160).
		AddData(btcutil.Hash160(redeem)).AddOp(txscript.OP_EQUAL).Script()
	require.NoError(t, err)
	sig, err := txscript.NewScriptBuilder().AddData(redeem).Script()
	require.NoError(t, err)
	wpkh, err := txscript.NewScriptBuilder().AddOp(txscript.OP_0).
		AddData(make([]byte, 20)).Script()
	require.NoError(t, err)
	op1 := wire.OutPoint{Hash: chainhash.Hash{1}}
	op2 := wire.OutPoint{Hash: chainhash.Hash{2}}
	view.entries[op1] = NewUtxoEntry(wire.NewTxOut(10, p2sh), 1, false)
	view.entries[op2] = NewUtxoEntry(wire.NewTxOut(15, wpkh), 1, false)
	msg.AddTxIn(wire.NewTxIn(&op1, sig, nil))
	msg.AddTxIn(wire.NewTxIn(&op2, nil, nil))
	msg.AddTxOut(wire.NewTxOut(21, []byte{txscript.OP_CHECKSIG}))
	return btcutil.NewTx(msg), view
}

func TestGetSigOpCostNeedsAllPreviousOutputs(t *testing.T) {
	for _, witness := range []bool{false, true} {
		for _, spent := range []bool{false, true} {
			for i := 0; i < 2; i++ {
				t.Run(fmt.Sprintf("witness=%t/spent=%t/input=%d", witness, spent, i), func(t *testing.T) {
					tx, view := sigOpFixture(t)
					op := tx.MsgTx().TxIn[i].PreviousOutPoint
					if spent {
						view.LookupEntry(op).Spend()
					} else {
						delete(view.entries, op)
					}
					_, inputErr := CheckTransactionInputs(tx, 7, view, &chaincfg.RegressionNetParams)
					var rule RuleError
					require.ErrorAs(t, inputErr, &rule)
					require.Equal(t, ErrMissingTxOut, rule.ErrorCode)
					_, p2shErr := CountP2SHSigOps(tx, false, view)
					require.Error(t, p2shErr)
					cost, err := GetSigOpCost(tx, false, view, true, witness)
					require.Equal(t, p2shErr, err)
					require.Zero(t, cost)
				})
			}
		}
	}
}

func TestGetSigOpCostActivationAndCoinbase(t *testing.T) {
	tx, view := sigOpFixture(t)
	for _, test := range []struct {
		p2sh, witness, coinbase bool
		want                    int
	}{
		{false, false, false, 4},
		{true, false, false, 8},
		{false, true, false, 5},
		{true, true, false, 9},
		{true, true, true, 4},
	} {
		cost, err := GetSigOpCost(tx, test.coinbase, view, test.p2sh, test.witness)
		require.NoError(t, err)
		require.Equal(t, test.want, cost)
	}
	fee, err := CheckTransactionInputs(tx, 7, view, &chaincfg.RegressionNetParams)
	require.NoError(t, err)
	require.EqualValues(t, 4, fee)
}

func TestGetSigOpCostSameBlockChild(t *testing.T) {
	child, view := sigOpFixture(t)
	op := &child.MsgTx().TxIn[0].PreviousOutPoint
	previous := view.LookupEntry(*op)
	delete(view.entries, *op)
	parent := wire.NewMsgTx(1)
	parent.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{3}}, nil, nil))
	parent.AddTxOut(wire.NewTxOut(previous.Amount(), previous.PkScript()))
	op.Hash = parent.TxHash()
	msg := wire.NewMsgBlock(&wire.BlockHeader{})
	coinbase := wire.NewMsgTx(1)
	coinbase.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex}, []byte{1, 1}, nil))
	coinbase.AddTxOut(wire.NewTxOut(1, []byte{txscript.OP_TRUE}))
	require.NoError(t, msg.AddTransaction(coinbase))
	require.NoError(t, msg.AddTransaction(parent))
	require.NoError(t, msg.AddTransaction(child.MsgTx()))
	block := btcutil.NewBlock(msg)
	block.SetHeight(7)
	needed := view.findInputsToFetch(block)
	require.Len(t, needed, 1)
	require.Equal(t, parent.TxIn[0].PreviousOutPoint, needed[0])
	cost, err := GetSigOpCost(child, false, view, true, true)
	require.NoError(t, err)
	require.Equal(t, 9, cost)
}
