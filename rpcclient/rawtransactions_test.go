// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func rpcTransaction(witness bool) *wire.MsgTx {
	tx := wire.NewMsgTx(2)
	op := wire.OutPoint{Hash: chainhash.Hash{1, 2, 3}, Index: 4}
	in := wire.NewTxIn(&op, []byte{0x51}, nil)
	if witness {
		in.Witness = wire.TxWitness{{1, 2}}
	}
	tx.AddTxIn(in)
	tx.AddTxOut(wire.NewTxOut(42, []byte{0x51}))
	return tx
}

func TestMempoolAcceptRetainsInputs(t *testing.T) {
	for _, witness := range []bool{false, true} {
		tx := rpcTransaction(witness)
		in, out := tx.TxIn[0], tx.TxOut[0]
		step := rpcStep{"testmempoolaccept", fmt.Sprintf(`[[%q],0.01]`, encodeTxHex(t, tx)), `[{"allowed":true}]`}
		client := scriptedRPC(t, step)
		setBackendVersion(client, BtcdPost2401)
		got, err := client.TestMempoolAccept([]*wire.MsgTx{tx}, 0.01)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Same(t, in, tx.TxIn[0])
		require.Same(t, out, tx.TxOut[0])
	}
}

func TestConcurrentMempoolProbes(t *testing.T) {
	tx := rpcTransaction(true)
	const readers = 16
	steps := make([]rpcStep, readers)
	for i := range steps {
		steps[i] = rpcStep{"testmempoolaccept", fmt.Sprintf(`[[%q],0]`, encodeTxHex(t, tx)), `[{"allowed":true}]`}
	}
	client := scriptedRPC(t, steps...)
	setBackendVersion(client, BtcdPost2401)
	results := make(chan error, readers)
	for range readers {
		go func() {
			_, err := client.TestMempoolAccept([]*wire.MsgTx{tx}, 0)
			results <- err
		}()
	}
	for range readers {
		require.NoError(t, awaitRPC(t, results))
	}
}

func TestMempoolMissingInputs(t *testing.T) {
	client := scriptedRPC(t)
	setBackendVersion(client, BtcdPost2401)
	for _, bad := range []*wire.MsgTx{nil, {TxIn: []*wire.TxIn{nil}}, {TxOut: []*wire.TxOut{nil}}, wire.NewMsgTx(2)} {
		got, err := client.TestMempoolAccept([]*wire.MsgTx{rpcTransaction(true), bad}, 0)
		require.ErrorIs(t, err, ErrInvalidParam)
		require.Nil(t, got)
	}
}

func TestIncompleteRawTransactionRequests(t *testing.T) {
	client := scriptedRPC(t)
	for _, tx := range []*wire.MsgTx{nil, {TxIn: []*wire.TxIn{nil}}, {TxOut: []*wire.TxOut{nil}}} {
		for _, future := range []chan *Response{
			client.SendRawTransactionAsync(tx, false),
			client.FundRawTransactionAsync(tx, btcjson.FundRawTransactionOpts{}, nil),
			client.SignRawTransactionAsync(tx),
			client.SignRawTransaction2Async(tx, nil),
			client.SignRawTransaction3Async(tx, nil, nil),
			client.SignRawTransaction4Async(tx, nil, nil, SigHashAll),
			client.SignRawTransactionWithWalletAsync(tx),
			client.SignRawTransactionWithWallet2Async(tx, nil),
			client.SignRawTransactionWithWallet3Async(tx, nil, SigHashAll),
		} {
			require.Len(t, future, 1)
			_, err := ReceiveFuture(future)
			require.ErrorIs(t, err, ErrInvalidParam)
		}
	}
}

func TestSendRawTransactionOptions(t *testing.T) {
	tx := rpcTransaction(true)
	raw := encodeTxHex(t, tx)
	id := tx.TxHash()
	for _, tc := range []struct {
		version  BackendVersion
		highFees bool
		option   string
	}{
		{BitcoindPre19, false, "false"},
		{BitcoindPre19, true, "true"},
		{BitcoindPost25, false, "0.1"},
		{BtcdPost2401, true, "0"},
	} {
		client := scriptedRPC(t, rpcStep{"sendrawtransaction", fmt.Sprintf(`[%q,%s]`, raw, tc.option), replyJSON(t, id.String())})
		setBackendVersion(client, tc.version)
		got, err := client.SendRawTransaction(tx, tc.highFees)
		require.NoError(t, err)
		require.Equal(t, &id, got)
	}
	for _, data := range []string{"null", `""`, `"a"`} {
		got, err := FutureSendRawTransactionResult(snapshotResult(data)).Receive()
		require.Error(t, err)
		require.Nil(t, got)
	}
}
