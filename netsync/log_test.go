// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

// A library caller can use the manager without installing a logger.
func TestSyncManagerDefaultLogging(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	sm, err := New(&Config{
		Chain:              createNetsyncTestChain(t, params),
		ChainParams:        params,
		DisableCheckpoints: true,
		MaxPeers:           1,
	})
	require.NoError(t, err)
	sm.Start()
	t.Cleanup(func() { require.NoError(t, sm.Stop()) })
	require.Zero(t, sm.SyncPeerID())
	require.False(t, sm.IsCurrent())
}
