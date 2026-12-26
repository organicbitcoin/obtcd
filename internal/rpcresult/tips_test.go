// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package rpcresult

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

func TestChainTipsReplaceSnapshot(t *testing.T) {
	id := strings.Repeat("a", 64)
	other := strings.Repeat("B", 64)
	want := ChainTips{
		{Height: 4, Hash: other, BranchLen: 2, Status: "valid-fork"},
		{Height: 3, Hash: id, Status: "active"},
	}
	data, err := json.Marshal(want)
	require.NoError(t, err)
	var got ChainTips
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, want, got)

	for _, invalid := range []string{
		"null", "[]", "{}", "[null]",
		strings.Replace(string(data), id, strings.ToLower(other), 1),
		strings.Replace(string(data), id, strings.Repeat("x", 64), 1),
		strings.Replace(string(data), other, strings.Repeat("0", 64), 1),
		strings.Replace(string(data), "valid-fork", "", 1),
		strings.Replace(string(data), `"branchlen":2`, `"branchlen":0`, 1),
	} {
		require.Error(t, json.Unmarshal([]byte(invalid), &got))
		require.Equal(t, want, got)
	}
	genesis := []*btcjson.GetChainTipsResult{{Hash: id, Status: "active"}}
	data, err = json.Marshal(genesis)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, ChainTips(genesis), got)
}
