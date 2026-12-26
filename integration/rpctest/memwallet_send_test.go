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
