// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package btcjson_test

import (
	"encoding/json"
	"net/url"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

func TestZMQInvalidOutput(t *testing.T) {
	bad := btcjson.GetZmqNotificationResult{{Type: "test"}}
	_, err := json.Marshal(&bad)
	require.Error(t, err)
	bad[0].Address = &url.URL{Path: "relative"}
	_, err = json.Marshal(bad)
	require.Error(t, err)
}

func TestZMQRoundTrip(t *testing.T) {
	for _, raw := range []string{
		`null`,
		`[]`,
		`[{"address":"ipc:///tmp/example","type":"pubsequence","hwm":0}]`,
		`[{"address":"tcp://[::1]:2345","type":"pubrawtx","hwm":1},{"address":"tcp://127.0.0.1:2346","type":"other","hwm":50}]`,
	} {
		var result btcjson.GetZmqNotificationResult
		require.NoError(t, json.Unmarshal([]byte(raw), &result))
		for _, value := range []any{result, &result} {
			got, err := json.Marshal(value)
			require.NoError(t, err)
			require.JSONEq(t, raw, string(got))
		}
	}
}

func TestZMQAtomicDecode(t *testing.T) {
	const entry = `{"type":"pubrawblock","address":"tcp://127.0.0.1:28332","hwm":0}`
	before := "[" + entry + "]"
	var result btcjson.GetZmqNotificationResult
	require.NoError(t, json.Unmarshal([]byte(before), &result))
	for _, invalid := range []string{
		`null`, `{}`, `{"type":"missing"}`, `{"address":"tcp://127.0.0.1:2345"}`,
		`{"type":"sample","address":"%zz"}`,
		`{"type":"sample","address":"relative"}`,
		`{"type":"sample","address":"ipc:///tmp/example","hwm":-1}`,
	} {
		require.Error(t, json.Unmarshal([]byte("["+entry+","+invalid+"]"), &result))
		got, err := json.Marshal(result)
		require.NoError(t, err)
		require.JSONEq(t, before, string(got))
	}
}
