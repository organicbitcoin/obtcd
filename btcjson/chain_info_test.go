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
	require.Equal(t, "active", info.Bip9SoftForks["csv"].Status)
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
	require.Equal(t, info.Bip9SoftForks["csv"], info.UnifiedSoftForks.SoftForks["csv"].BIP9SoftForkDescription)

	for _, raw := range []string{`{"softforks":123}`, `{"softforks":["invalid"]}`, `{"softforks":{"csv":true}}`} {
		require.Error(t, json.Unmarshal([]byte(raw), &info))
		require.Equal(t, "obtcregtest", info.Chain)
	}
	// Older OBTC nodes omitted the colliding softforks field entirely.
	require.NoError(t, json.Unmarshal([]byte(`{"bip9_softforks":{"csv":{"status":"active"}}}`), &info))
	require.Nil(t, info.UnifiedSoftForks)
	require.NotNil(t, info.SoftForks)
	require.Equal(t, "active", info.Bip9SoftForks["csv"].Status)
	require.NoError(t, json.Unmarshal([]byte(`{}`), &info))
	require.Equal(t, GetBlockChainInfoResult{}, info)
}

func TestChainInfoEncodeForkLayouts(t *testing.T) {
	legacy := &SoftForks{
		SoftForks:     []*SoftForkDescription{{ID: "bip34", Version: 2}},
		Bip9SoftForks: map[string]*Bip9SoftForkDescription{"csv": {Status: "active"}},
	}
	unified := &UnifiedSoftForks{SoftForks: map[string]*UnifiedSoftFork{
		"bip34": {Type: "buried", Active: true, Height: 0},
		"csv":   {Type: "bip9", Active: true, BIP9SoftForkDescription: legacy.Bip9SoftForks["csv"]},
	}}
	for _, tc := range []struct {
		name       string
		legacy     *SoftForks
		unified    *UnifiedSoftForks
		wantLayout byte
	}{
		{"omitted", nil, nil, 0},
		{"legacy", legacy, nil, '['},
		{"unified", nil, unified, '{'},
		{"both", legacy, unified, '{'},
		{"empty list", &SoftForks{SoftForks: []*SoftForkDescription{}}, nil, '['},
		{"empty map", nil, &UnifiedSoftForks{SoftForks: map[string]*UnifiedSoftFork{}}, '{'},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := GetBlockChainInfoResult{
				Chain: "test", Blocks: 12, BestBlockHash: "tip",
				SoftForks: tc.legacy, UnifiedSoftForks: tc.unified,
			}
			raw, err := json.Marshal(info)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &fields))
			if tc.wantLayout == 0 {
				require.NotContains(t, fields, "softforks")
			} else {
				require.NotEmpty(t, fields["softforks"])
				require.Equal(t, tc.wantLayout, fields["softforks"][0])
			}
			var got GetBlockChainInfoResult
			require.NoError(t, json.Unmarshal(raw, &got))
			require.Equal(t, info.Blocks, got.Blocks)
			require.Equal(t, info.Chain, got.Chain)
			require.Equal(t, info.BestBlockHash, got.BestBlockHash)
			require.Equal(t, tc.unified, got.UnifiedSoftForks)
			if tc.legacy != nil {
				require.NotNil(t, got.SoftForks)
				require.Equal(t, tc.legacy.Bip9SoftForks, got.Bip9SoftForks)
				if tc.unified == nil {
					require.Equal(t, tc.legacy.SoftForks, got.SoftForks.SoftForks)
				}
			}
		})
	}
}

func TestUnifiedSoftForkHeightPresence(t *testing.T) {
	for _, tc := range []struct {
		fork UnifiedSoftFork
		want string
	}{
		{UnifiedSoftFork{Type: "buried", Active: true}, `{"type":"buried","height":0,"active":true}`},
		{UnifiedSoftFork{Type: "bip9"}, `{"type":"bip9","active":false}`},
		{UnifiedSoftFork{Type: "bip9", Height: 123, Active: true}, `{"type":"bip9","height":123,"active":true}`},
	} {
		data, err := json.Marshal(tc.fork)
		require.NoError(t, err)
		require.JSONEq(t, tc.want, string(data))
	}
}

func TestChainInfoRejectsNullDeploymentEntries(t *testing.T) {
	// An absent collection is allowed. A present entry must be usable by
	// clients that iterate the deployment statuses.
	for _, raw := range []string{
		`{"chain":"new","softforks":[{"id":"bip34"},null]}`,
		`{"chain":"new","softforks":{"bip34":null}}`,
		`{"chain":"new","bip9_softforks":{"csv":null}}`,
	} {
		got := GetBlockChainInfoResult{Chain: "previous", Blocks: 100}
		require.Error(t, json.Unmarshal([]byte(raw), &got), raw)
		require.Equal(t, GetBlockChainInfoResult{Chain: "previous", Blocks: 100}, got)
	}
	var empty GetBlockChainInfoResult
	require.NoError(t, json.Unmarshal([]byte(`{"softforks":null,"bip9_softforks":null}`), &empty))
	require.Nil(t, empty.UnifiedSoftForks)
}

func TestChainInfoPruneHeight(t *testing.T) {
	for _, test := range []struct {
		name   string
		pruned bool
		height int32
	}{
		{"archive", false, 0},
		{"full history with prune enabled", true, 0},
		{"pruned", true, 42},
	} {
		t.Run(test.name, func(t *testing.T) {
			info := GetBlockChainInfoResult{Chain: "regtest", Pruned: test.pruned, PruneHeight: test.height}
			raw, err := json.Marshal(info)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &fields))
			_, ok := fields["pruneheight"]
			require.Equal(t, test.pruned, ok)
			var decoded GetBlockChainInfoResult
			require.NoError(t, json.Unmarshal(raw, &decoded))
			require.Equal(t, info, decoded)
		})
	}
}
