// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

func TestMempoolCounters(t *testing.T) {
	client := scriptedRPC(t,
		rpcStep{"getmempoolinfo", `[]`, `{"size":0,"bytes":0}`},
		rpcStep{"getmempoolinfo", `[]`, `{"size":2,"bytes":9007199254740993,"usage":270}`},
	)
	empty, err := client.GetMempoolInfo()
	require.NoError(t, err)
	require.Equal(t, &btcjson.GetMempoolInfoResult{}, empty)
	used, err := client.GetMempoolInfoAsync().Receive()
	require.NoError(t, err)
	require.Equal(t, &btcjson.GetMempoolInfoResult{Size: 2, Bytes: 9007199254740993}, used)
	for _, raw := range []string{`null`, `{}`, `{"size":0}`, `{"size":null,"bytes":0}`,
		`{"size":0,"bytes":1}`, `{"size":1,"bytes":0}`, `{"size":2,"bytes":1}`,
		`{"size":-1,"bytes":0}`, `{"size":1,"bytes":-1}`, `{"size":0,"bytes":"0"}`} {
		got, err := FutureGetMempoolInfoResult(snapshotResult(raw)).Receive()
		require.Error(t, err, raw)
		require.Nil(t, got)
	}
}
