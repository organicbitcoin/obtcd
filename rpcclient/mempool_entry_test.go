// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMempoolEntryFormats(t *testing.T) {
	id, parent := strings.Repeat("12", 32), strings.Repeat("34", 32)
	params := fmt.Sprintf(`[%q]`, id)
	modern := fmt.Sprintf(`{"vsize":120,"weight":480,"height":3,"depends":[%q],"wtxid":%q}`, parent, id)
	client := scriptedRPC(t,
		rpcStep{"getmempoolentry", params, `{"size":200,"depends":[]}`},
		rpcStep{"getmempoolentry", params, modern},
		rpcStep{"getrawmempool", `[true]`, fmt.Sprintf(`{%q:%s}`, id, modern)},
	)
	legacy, err := client.GetMempoolEntry(id)
	require.NoError(t, err)
	require.EqualValues(t, 200, legacy.Size)
	entry, err := client.GetMempoolEntry(id)
	require.NoError(t, err)
	require.EqualValues(t, 120, entry.VSize)
	require.Equal(t, id, entry.WTxId)
	require.Equal(t, []string{parent}, entry.Depends)
	pool, err := client.GetRawMempoolVerbose()
	require.NoError(t, err)
	require.Equal(t, entry.VSize, pool[id].Vsize)
	require.Equal(t, entry.Depends, pool[id].Depends)
}

func TestMempoolEntryFailures(t *testing.T) {
	id, other := strings.Repeat("12", 32), strings.Repeat("34", 32)
	for _, raw := range []string{
		`null`, `{}`, `{"size":-1}`, `{"size":90,"vsize":-1}`,
		`{"size":90,"height":-1}`, `{"size":90,"weight":-1}`,
		`{"vsize":1,"depends":[null]}`, `{"size":1,"depends":["ab"]}`,
	} {
		entry, err := FutureGetMempoolEntryResult(snapshotResult(raw)).Receive()
		require.Error(t, err, raw)
		require.Nil(t, entry)
		mixed := fmt.Sprintf(`{%q:{"size":1},%q:%s}`, id, other, raw)
		pool, err := FutureGetRawMempoolVerboseResult(snapshotResult(mixed)).Receive()
		require.Error(t, err, raw)
		require.Nil(t, pool)
	}
	_, err := FutureGetMempoolEntryResult(snapshotResult(`{"size":1,"wtxid":"ab"}`)).Receive()
	require.ErrorContains(t, err, "wtxid")
}
