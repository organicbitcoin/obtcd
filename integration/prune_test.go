// Copyright (c) 2023 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// This file is ignored during the regular tests due to the following build tag.
//go:build rpctest
// +build rpctest

package integration

import (
	"encoding/json"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/stretchr/testify/require"
)

func TestPrune(t *testing.T) {
	t.Parallel()

	// Boilerplate code to make a pruned node.
	btcdCfg := []string{"--prune=1536"}
	r, err := rpctest.New(&chaincfg.SimNetParams, nil, btcdCfg, "")
	require.NoError(t, err)

	t.Cleanup(func() { require.NoError(t, r.TearDown()) })
	require.NoError(t, r.SetUp(false, 0))

	// Check that the rpc call for block chain info comes back correctly.
	chainInfo, err := r.Client.GetBlockChainInfo()
	require.NoError(t, err)

	require.True(t, chainInfo.Pruned)
	require.Zero(t, chainInfo.PruneHeight)
	require.Len(t, chainInfo.ChainWork, 64)
	// A zero height can be lost when encoding an optional integer.
	// Inspect the JSON as well as the decoded Go result.
	raw, err := r.Client.RawRequest("getblockchaininfo", nil)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fields))
	require.Equal(t, "0", string(fields["pruneheight"]))
}
