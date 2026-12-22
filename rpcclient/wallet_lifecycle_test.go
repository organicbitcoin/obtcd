// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

// The transport only exchanges JSON in memory. No wallet or files are created.
func TestWalletLifecycleRPC(t *testing.T) {
	client := scriptedRPC(t,
		rpcStep{"createwallet", `[""]`, `{"name":""}`},
		rpcStep{"createwallet", `["watch",true,true,"",true]`, `{"name":"watch","warning":"notice"}`},
		rpcStep{"getwalletinfo", `[]`, `{"walletname":"watch","walletversion":1,"scanning":{"duration":2,"progress":0.4}}`},
		rpcStep{"backupwallet", `["example.dat"]`, `null`},
		rpcStep{"dumpwallet", `["example.txt"]`, `{"filename":"example.txt"}`},
		rpcStep{"importwallet", `["example.txt"]`, `null`},
		rpcStep{"unloadwallet", `["watch"]`, `null`},
		rpcStep{"loadwallet", `["watch"]`, `{"name":"watch","warning":"notice"}`},
		rpcStep{"unloadwallet", `[]`, `null`},
	)
	unnamed, err := client.CreateWallet("")
	require.NoError(t, err)
	require.Empty(t, unnamed.Name)
	created, err := client.CreateWallet("watch", WithCreateWalletDisablePrivateKeys(), WithCreateWalletBlank(),
		WithCreateWalletPassphrase(""), WithCreateWalletAvoidReuse())
	require.NoError(t, err)
	require.Equal(t, "notice", created.Warning)
	require.Equal(t, "watch", created.Name)
	info, err := client.GetWalletInfo()
	require.NoError(t, err)
	require.Equal(t, created.Name, info.WalletName)
	require.Equal(t, btcjson.ScanProgress{Duration: 2, Progress: 0.4}, info.Scanning.Value)
	require.NoError(t, client.BackupWallet("example.dat"))
	dumped, err := client.DumpWallet("example.txt")
	require.NoError(t, err)
	require.Equal(t, "example.txt", dumped.Filename)
	require.NoError(t, client.ImportWallet(dumped.Filename))
	require.NoError(t, client.UnloadWallet(&created.Name))
	loaded, err := client.LoadWallet(created.Name)
	require.NoError(t, err)
	require.Equal(t, created.Name, loaded.Name)
	require.Equal(t, created.Warning, loaded.Warning)
	require.NoError(t, client.UnloadWallet(nil))
}

func TestWalletOperationNoPartialResult(t *testing.T) {
	for _, raw := range []string{`null`, `{}`, `{"name":null,"filename":null}`, `{"name":"watch","warning":1,"filename":1}`} {
		loaded, err := FutureLoadWalletResult(snapshotResult(raw)).Receive()
		require.Error(t, err, raw)
		require.Nil(t, loaded)
		created, err := FutureCreateWalletResult(snapshotResult(raw)).Receive()
		require.Error(t, err, raw)
		require.Nil(t, created)
		dumped, err := FutureDumpWalletResult(snapshotResult(raw)).Receive()
		require.Error(t, err, raw)
		require.Nil(t, dumped)
	}
	for _, raw := range []string{`null`, `{}`, `{"walletversion":1,"scanning":{}}`} {
		info, err := FutureGetWalletInfoResult(snapshotResult(raw)).Receive()
		require.Error(t, err, raw)
		require.Nil(t, info)
	}
	client := scriptedRPC(t)
	result, err := client.CreateWallet("watch", nil)
	require.ErrorIs(t, err, ErrInvalidParam)
	require.Nil(t, result)
}
