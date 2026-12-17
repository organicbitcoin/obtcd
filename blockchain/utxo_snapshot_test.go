// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestPublicUtxoSnapshots(t *testing.T) {
	chain, params, cleanup := utxoCacheTestChain(t.Name())
	defer cleanup()
	missing, tip, err := chain.FetchUtxoEntryAtTip(outpointFromInt(42))
	require.NoError(t, err)
	require.Nil(t, missing)
	require.Equal(t, *params.GenesisHash, tip.Hash)
	for i, name := range []string{"entry", "transaction view", "view tip"} {
		t.Run(name, func(t *testing.T) {
			op := outpointFromInt(17 + i)
			out := wire.NewTxOut(42, []byte{txscript.OP_TRUE})
			require.NoError(t, chain.utxoCache.addTxOut(op, out, false, 0))
			var coin *UtxoEntry
			switch name {
			case "entry":
				var err error
				coin, err = chain.FetchUtxoEntry(op)
				require.NoError(t, err)
			default:
				msg := wire.NewMsgTx(1)
				msg.AddTxIn(wire.NewTxIn(&op, nil, nil))
				view, err := chain.FetchUtxoView(btcutil.NewTx(msg))
				require.NoError(t, err)
				if name == "view tip" {
					require.Equal(t, params.GenesisHash, view.BestHash())
					return
				}
				coin = view.LookupEntry(op)
			}
			require.NotNil(t, coin)
			coin.Spend()
			coin.PkScript()[0] = txscript.OP_FALSE
			check := func() {
				t.Helper()
				got, best, err := chain.FetchUtxoEntryAtTip(op)
				require.NoError(t, err)
				require.Equal(t, *params.GenesisHash, best.Hash)
				require.NotNil(t, got)
				require.False(t, got.IsSpent())
				require.Equal(t, []byte{txscript.OP_TRUE}, got.PkScript())
				require.EqualValues(t, 42, got.Amount())
			}
			check()
			require.NoError(t, chain.FlushUtxoCache(FlushRequired))
			check()
		})
	}
}
