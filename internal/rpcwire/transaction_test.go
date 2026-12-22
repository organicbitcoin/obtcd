// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcwire

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestSingleTransaction(t *testing.T) {
	for _, witness := range []wire.TxWitness{nil, {{1, 2}}} {
		tx := wire.NewMsgTx(2)
		tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, nil, witness))
		tx.AddTxOut(wire.NewTxOut(42, []byte{0x51}))
		var buf bytes.Buffer
		require.NoError(t, tx.Serialize(&buf))
		for _, decode := range []func([]byte) (*wire.MsgTx, error){DecodeTx, DecodeDraft} {
			data := bytes.Clone(buf.Bytes())
			got, err := decode(data)
			require.NoError(t, err)
			require.Equal(t, tx.TxHash(), got.TxHash())
			require.Equal(t, tx.TxIn[0].Witness, got.TxIn[0].Witness)
			for _, bad := range [][]byte{nil, data[:len(data)-1], append(data, 0), bytes.Repeat(data, 2)} {
				got, err := decode(bad)
				require.Error(t, err)
				require.Nil(t, got)
			}
		}
	}
}

func TestDraftWithoutInputs(t *testing.T) {
	tx := wire.NewMsgTx(2)
	tx.AddTxOut(wire.NewTxOut(1, []byte{0x51}))
	var buf bytes.Buffer
	require.NoError(t, tx.SerializeNoWitness(&buf))
	_, err := DecodeTx(buf.Bytes())
	require.Error(t, err)
	got, err := DecodeDraft(buf.Bytes())
	require.NoError(t, err)
	require.Empty(t, got.TxIn)
	require.Equal(t, tx.TxOut, got.TxOut)
	got, err = DecodeDraft(append(buf.Bytes(), 0))
	require.Error(t, err)
	require.Nil(t, got)
}
