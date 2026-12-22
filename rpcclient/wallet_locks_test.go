// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"errors"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestWalletOutpointLocks(t *testing.T) {
	ops := []*wire.OutPoint{
		{Hash: chainhash.Hash{0x71}, Index: 0},
		{Hash: chainhash.Hash{0x79}, Index: 4294967295},
	}
	points := fmt.Sprintf(`[{"txid":%q,"vout":0},{"txid":%q,"vout":4294967295}]`, ops[0].Hash.String(), ops[1].Hash.String())
	client := scriptedRPC(t,
		rpcStep{"lockunspent", `[false,` + points + `]`, `true`},
		rpcStep{"listlockunspent", `[]`, points},
		rpcStep{"lockunspent", `[true,[]]`, `true`},
		rpcStep{"listlockunspent", `[]`, `[]`},
		rpcStep{"settxfee", `[0.00001]`, `true`},
	)
	require.NoError(t, client.LockUnspent(false, ops))
	locked, err := client.ListLockUnspent()
	require.NoError(t, err)
	require.Equal(t, ops, locked)
	require.NoError(t, client.LockUnspent(true, nil))
	locked, err = client.ListLockUnspent()
	require.NoError(t, err)
	require.Equal(t, []*wire.OutPoint{}, locked)
	require.NoError(t, client.SetTxFee(1000))
	require.ErrorIs(t, client.LockUnspent(false, []*wire.OutPoint{ops[0], nil}), ErrInvalidParam)
}

func TestWalletActionRequiresSuccess(t *testing.T) {
	for _, raw := range []string{`false`, `null`, `"true"`, `{}`} {
		require.Error(t, FutureLockUnspentResult(snapshotResult(raw)).Receive(), raw)
		require.Error(t, FutureSetTxFeeResult(snapshotResult(raw)).Receive(), raw)
	}
	sentinel := errors.New("wallet unavailable")
	require.ErrorIs(t, FutureLockUnspentResult(newFutureError(sentinel)).Receive(), sentinel)
	require.ErrorIs(t, FutureSetTxFeeResult(newFutureError(sentinel)).Receive(), sentinel)
}

func TestWalletLockIncompleteResult(t *testing.T) {
	id := replyJSON(t, chainhash.Hash{}.String())
	for _, raw := range []string{`null`, `[null]`, `[{"vout":1}]`, `[{"txid":"ab","vout":0}]`,
		`[{"txid":` + id + `}]`, `[{"txid":` + id + `,"vout":null}]`,
		`[{"txid":` + id + `,"vout":2},{"txid":` + id + `,"vout":-1}]`} {
		ops, err := FutureListLockUnspentResult(snapshotResult(raw)).Receive()
		require.Error(t, err, raw)
		require.Nil(t, ops)
	}
}
