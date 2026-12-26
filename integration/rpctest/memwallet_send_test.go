// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpctest

import (
	"errors"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type testWalletRPC struct {
	filterErr error
	filters   []btcutil.Address
	submitted *wire.MsgTx
	sendErr   error
}

func (r *testWalletRPC) LoadTxFilter(_ bool, addrs []btcutil.Address, _ []wire.OutPoint) error {
	r.filters = append(r.filters, addrs...)
	return r.filterErr
}

func (r *testWalletRPC) SendRawTransaction(tx *wire.MsgTx, _ bool) (*chainhash.Hash, error) {
	r.submitted = tx
	if r.sendErr != nil {
		return nil, r.sendErr
	}
	id := tx.TxHash()
	return &id, nil
}

func TestMemWalletFilterRetry(t *testing.T) {
	w := newTestMemWallet(t, &chaincfg.ObtcRegTestParams)
	w.currentHeight = 120
	addTestUTXO(t, w, 0, 100_000, 1, 100)
	out := []*wire.TxOut{newTestOutput(t, w.coinbaseAddr, 50_000)}

	// Requesting an address before harness setup must not consume an index.
	_, err := w.NewAddress()
	require.Error(t, err)
	require.Len(t, w.addrs, 1)
	require.EqualValues(t, 1, w.hdIndex)

	rpc := &testWalletRPC{filterErr: errors.New("filter unavailable")}
	w.SetRPCClient(rpc)
	_, err = w.SendOutputs(out, 10)
	require.ErrorIs(t, err, rpc.filterErr)
	require.Nil(t, rpc.submitted)
	require.EqualValues(t, 100_000, w.ConfirmedBalance())
	require.Len(t, w.addrs, 1)
	require.EqualValues(t, 1, w.hdIndex)

	rpc.filterErr = nil
	id, err := w.SendOutputs(out, 10)
	require.NoError(t, err)
	require.Equal(t, rpc.submitted.TxHash(), *id)
	require.Len(t, rpc.filters, 2)
	require.Equal(t, rpc.filters[0], rpc.filters[1])
	require.Equal(t, rpc.filters[1], w.addrs[1])
	require.EqualValues(t, 2, w.hdIndex)
	require.Zero(t, w.ConfirmedBalance())
}

func TestMemWalletPaymentResult(t *testing.T) {
	for _, test := range []struct {
		name  string
		err   error
		retry bool
	}{
		{"policy", &btcjson.RPCError{Code: btcjson.ErrRPCTxRejected}, true},
		{"not accepted", &btcjson.RPCError{Code: btcjson.ErrRPCTxError}, true},
		{"confirmed", &btcjson.RPCError{Code: btcjson.ErrRPCTxAlreadyInChain}, false},
		{"response unavailable", errors.New("connection closed"), false},
	} {
		for _, change := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/change=%v", test.name, change), func(t *testing.T) {
				w := newTestMemWallet(t, &chaincfg.ObtcRegTestParams)
				w.currentHeight = 120
				addTestUTXO(t, w, 0, 100_000, 1, 100)
				addTestUTXO(t, w, 0, 100_000, 2, 101)
				out := []*wire.TxOut{newTestOutput(t, w.coinbaseAddr, 150_000)}
				send := w.SendOutputsWithoutChange
				if change {
					send = w.SendOutputs
				}
				rpc := &testWalletRPC{sendErr: test.err}
				w.SetRPCClient(rpc)
				id, err := send(out, 10)
				require.ErrorIs(t, err, test.err)
				require.Nil(t, id)
				require.Len(t, rpc.submitted.TxIn, 2)
				if !test.retry {
					require.Zero(t, w.ConfirmedBalance())
					return
				}
				require.EqualValues(t, 200_000, w.ConfirmedBalance())
				rpc.sendErr = nil
				id, err = send(out, 10)
				require.NoError(t, err)
				require.Equal(t, rpc.submitted.TxHash(), *id)
				require.Zero(t, w.ConfirmedBalance())
			})
		}
	}
}

func TestMemWalletPaymentBeforeSetup(t *testing.T) {
	w := newTestMemWallet(t, &chaincfg.ObtcRegTestParams)
	w.currentHeight = 120
	addTestUTXO(t, w, 0, 100_000, 1, 100)
	out := []*wire.TxOut{newTestOutput(t, w.coinbaseAddr, 50_000)}
	_, err := w.SendOutputsWithoutChange(out, 10)
	require.Error(t, err)
	require.EqualValues(t, 100_000, w.ConfirmedBalance())
	_, err = w.SendOutputs(out, 10)
	require.Error(t, err)
	require.EqualValues(t, 100_000, w.ConfirmedBalance())
}

// A change output can also increase the size of the output count from
// one to three bytes. Charge the requested rate for the whole transaction.
func TestMemWalletChangeFee(t *testing.T) {
	for _, count := range []int{1, 252, 253} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			w := newTestMemWallet(t, &chaincfg.ObtcRegTestParams)
			w.currentHeight = 120
			const input, payment, rate = 1_000_000, 2_000, 10
			addTestUTXO(t, w, 0, input, 1, 100)
			w.SetRPCClient(&testWalletRPC{})
			out := make([]*wire.TxOut, count)
			for i := range out {
				out[i] = newTestOutput(t, w.coinbaseAddr, payment)
			}
			tx, err := w.CreateTransaction(out, rate, true)
			require.NoError(t, err)
			require.Len(t, tx.TxOut, count+1)
			fee := input - int64(count*payment) - tx.TxOut[count].Value
			require.GreaterOrEqual(t, fee, int64(rate*tx.SerializeSize()))
			// Compare with a worst-case input to avoid depending on the
			// variable length of this particular transaction's script.
			tx.TxIn[0].SignatureScript = make([]byte, 108)
			require.EqualValues(t, rate*tx.SerializeSize(), fee)
		})
	}
}

func TestMemWalletSmallRemainder(t *testing.T) {
	// At 10 sat/B one input and two P2PKH outputs cost at most 2270.
	const payment = 50_000
	for _, remaining := range []int64{0, 1, 339, 340, 885, 886} {
		t.Run(fmt.Sprint(remaining), func(t *testing.T) {
			w := newTestMemWallet(t, &chaincfg.ObtcRegTestParams)
			w.currentHeight = 120
			addTestUTXO(t, w, 0, payment+1930+remaining, 1, 100)
			rpc := &testWalletRPC{}
			w.SetRPCClient(rpc)
			out := []*wire.TxOut{newTestOutput(t, w.coinbaseAddr, payment)}
			tx, err := w.CreateTransaction(out, 10, true)
			require.NoError(t, err)
			if remaining < 886 {
				require.Len(t, tx.TxOut, 1)
				require.Empty(t, rpc.filters)
				require.EqualValues(t, 1, w.hdIndex)
				return
			}
			require.Len(t, tx.TxOut, 2)
			require.EqualValues(t, 546, tx.TxOut[1].Value)
			require.Len(t, rpc.filters, 1)
		})
	}
}
