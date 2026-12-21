// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"fmt"
	"math"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

func TestExtensionMetadata(t *testing.T) {
	client := scriptedRPC(t,
		rpcStep{"debuglevel", `["show"]`, `"Supported subsystems [RPCS]"`},
		rpcStep{"debuglevel", `["RPCS=info"]`, `"Done."`},
		rpcStep{"version", `[]`, `{"api":{"major":1,"versionstring":"1.0.0"},"node":{"versionstring":"0.0.0","buildmetadata":"test"}}`},
	)
	status, err := client.DebugLevel("show")
	require.NoError(t, err)
	require.Contains(t, status, "RPCS")
	status, err = client.DebugLevelAsync("RPCS=info").Receive()
	require.NoError(t, err)
	require.Equal(t, "Done.", status)
	versions, err := client.Version()
	require.NoError(t, err)
	require.EqualValues(t, 1, versions["api"].Major)
	require.Equal(t, "test", versions["node"].BuildMetadata)
	_, err = client.Session()
	require.ErrorIs(t, err, ErrWebsocketsRequired)
	for _, id := range []uint64{0, math.MaxUint64} {
		got, err := FutureSessionResult(snapshotResult(fmt.Sprintf(`{"sessionid":%d}`, id))).Receive()
		require.NoError(t, err)
		require.Equal(t, id, got.SessionID)
	}
	for _, raw := range []string{`null`, `{}`, `{"sessionid":null}`, `{"sessionid":-1}`, `{"sessionid":18446744073709551616}`} {
		got, err := FutureSessionResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, got)
	}
	for _, raw := range []string{`null`, `[]`, `{"node":null}`, `{"api":{"versionstring":"1"},"node":{}}`} {
		got, err := FutureVersionResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, got)
	}
	_, err = FutureDebugLevelResult(snapshotResult(`null`)).Receive()
	require.Error(t, err)
}

func TestExtensionBlockLocators(t *testing.T) {
	a, b, stop := chainhash.Hash{1}, chainhash.Hash{2}, chainhash.Hash{3}
	client := scriptedRPC(t,
		rpcStep{"getheaders", `[[],""]`, `[]`},
		rpcStep{"getheaders", fmt.Sprintf(`[[%q,%q],%q]`, a.String(), b.String(), stop.String()), `["ff"]`},
	)
	got, err := client.GetHeaders(nil, nil)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Empty(t, got)
	got, err = client.GetHeaders([]chainhash.Hash{a, b}, &stop)
	require.ErrorContains(t, err, "entry 0")
	require.Nil(t, got)
}

// Use short synthetic byte strings to check the paired base64 fields.
// Decoding the first field must not expose a partial result on failure.
func TestWatchingWalletReply(t *testing.T) {
	client := scriptedRPC(t,
		rpcStep{"exportwatchingwallet", `["sample",true]`, `{"wallet":"AAEC","tx":"AwQ=","ignored":1}`},
		rpcStep{"exportwatchingwallet", `["",true]`, `{"wallet":"","tx":""}`},
	)
	wallet, history, err := client.ExportWatchingWallet("sample")
	require.NoError(t, err)
	require.Equal(t, []byte{0, 1, 2}, wallet)
	require.Equal(t, []byte{3, 4}, history)
	wallet, history, err = client.ExportWatchingWallet("")
	require.NoError(t, err)
	require.Empty(t, wallet)
	require.Empty(t, history)
	for _, raw := range []string{
		`null`, `{}`, `[1]`, `{"wallet":"AAEC"}`, `{"tx":"AwQ="}`,
		`{"wallet":null,"tx":"AwQ="}`, `{"wallet":[0],"tx":"AwQ="}`,
		`{"wallet":"AAEC","tx":null}`, `{"wallet":"AAEC","tx":[]}`,
		`{"wallet":"AAEC!","tx":"AwQ="}`, `{"wallet":"AAEC","tx":"AwQ=!"}`,
	} {
		wallet, history, err := FutureExportWatchingWalletResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, wallet)
		require.Nil(t, history)
	}
}
