// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package btcjson

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChainInfoDecodeForkLayouts(t *testing.T) {
	var info GetBlockChainInfoResult
	legacy := `{"chain":"legacy","softforks":[{"id":"bip34","version":2}],"bip9_softforks":{"csv":{"status":"active"}}}`
	require.NoError(t, json.Unmarshal([]byte(legacy), &info))
	require.Equal(t, "legacy", info.Chain)
	require.NotNil(t, info.SoftForks)
	require.Len(t, info.SoftForks.SoftForks, 1)
	require.Equal(t, "bip34", info.SoftForks.SoftForks[0].ID)
	require.Equal(t, "active", info.SoftForks.Bip9SoftForks["csv"].Status)
	require.Nil(t, info.UnifiedSoftForks)

	unified := `{"chain":"unified","softforks":{"bip34":{"type":"buried","height":2,"active":true}}}`
	require.NoError(t, json.Unmarshal([]byte(unified), &info))
	require.Nil(t, info.SoftForks)
	require.NotNil(t, info.UnifiedSoftForks)
	require.Equal(t, &UnifiedSoftFork{Type: "buried", Height: 2, Active: true}, info.UnifiedSoftForks.SoftForks["bip34"])

	both := `{"chain":"obtcregtest","softforks":{"csv":{"type":"bip9","bip9":{"status":"started"}}},"bip9_softforks":{"csv":{"status":"started"}}}`
	require.NoError(t, json.Unmarshal([]byte(both), &info))
	require.NotNil(t, info.SoftForks)
	require.NotNil(t, info.UnifiedSoftForks)
	require.NotNil(t, info.UnifiedSoftForks.SoftForks["csv"])
	require.Equal(t, info.SoftForks.Bip9SoftForks["csv"], info.UnifiedSoftForks.SoftForks["csv"].BIP9SoftForkDescription)

	for _, raw := range []string{`{"softforks":123}`, `{"softforks":["invalid"]}`, `{"softforks":{"csv":true}}`} {
		require.Error(t, json.Unmarshal([]byte(raw), &info))
		require.Equal(t, "obtcregtest", info.Chain)
	}
	// Older OBTC nodes omitted the colliding softforks field entirely.
	require.NoError(t, json.Unmarshal([]byte(`{"bip9_softforks":{"csv":{"status":"active"}}}`), &info))
	require.Nil(t, info.UnifiedSoftForks)
	require.NotNil(t, info.SoftForks)
	require.Equal(t, "active", info.SoftForks.Bip9SoftForks["csv"].Status)
	require.NoError(t, json.Unmarshal([]byte(`{}`), &info))
	require.Equal(t, GetBlockChainInfoResult{}, info)
}
