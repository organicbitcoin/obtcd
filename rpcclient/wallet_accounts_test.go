// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/stretchr/testify/require"
)

func TestWalletAccountCommands(t *testing.T) {
	addr := rpcAddress(t)
	key := replyJSON(t, addr.EncodeAddress())
	client := scriptedRPC(t,
		rpcStep{"createnewaccount", `["acct"]`, `null`},
		rpcStep{"getaccount", `[` + key + `]`, `""`},
		rpcStep{"setaccount", `[` + key + `,"acct"]`, `null`},
		rpcStep{"renameaccount", `["acct","next"]`, `null`},
		rpcStep{"move", `["","next",1e-8]`, `false`},
		rpcStep{"move", `["","next",1e-8,0]`, `true`},
		rpcStep{"move", `["next","",1e-8,1,"note"]`, `true`},
		rpcStep{"keypoolrefill", `[]`, `null`},
		rpcStep{"keypoolrefill", `[0]`, `null`},
	)
	require.NoError(t, client.CreateNewAccount("acct"))
	account, err := client.GetAccount(addr)
	require.NoError(t, err)
	require.Empty(t, account)
	require.NoError(t, client.SetAccount(addr, "acct"))
	require.NoError(t, client.RenameAccount("acct", "next"))
	ok, err := client.Move("", "next", 1)
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = client.MoveMinConf("", "next", 1, 0)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = client.MoveComment("next", "", 1, 1, "note")
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, client.KeyPoolRefill())
	require.NoError(t, client.KeyPoolRefillSize(0))
}

func TestWalletAccountErrors(t *testing.T) {
	client := scriptedRPC(t)
	_, err := client.GetAccount(nil)
	require.ErrorIs(t, err, ErrInvalidParam)
	require.ErrorIs(t, client.SetAccount((*btcutil.AddressPubKeyHash)(nil), "acct"), ErrInvalidParam)
	_, err = FutureGetAccountResult(snapshotResult(`null`)).Receive()
	require.Error(t, err)
	_, err = FutureMoveResult(snapshotResult(`null`)).Receive()
	require.Error(t, err)
}
