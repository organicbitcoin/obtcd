// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSyncManagerInvalidConfig(t *testing.T) {
	chain := createNetsyncTestChain(t, currentSyncParams())
	for _, tc := range []struct {
		name   string
		config *Config
	}{
		{"nil config", nil},
		{"nil chain", &Config{}},
		{"negative peers", &Config{Chain: chain, MaxPeers: -1}},
		{"queue size overflow", &Config{Chain: chain, MaxPeers: math.MaxInt/3 + 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				manager, err := New(tc.config)
				require.Error(t, err)
				require.Nil(t, manager)
			})
		})
	}
}

func TestSyncManagerDefaultChainParams(t *testing.T) {
	params := currentSyncParams()
	chain := createNetsyncTestChain(t, params)
	for _, count := range []int{0, 1, 125} {
		config := Config{Chain: chain, MaxPeers: count}
		sm, err := New(&config)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sm.Stop()) })
		require.Nil(t, config.ChainParams)
		require.Same(t, chain.ChainParams(), sm.chainParams)
		require.Equal(t, count*3, cap(sm.msgChan))
		sm.Start()
		require.Zero(t, sm.SyncPeerID())
		require.NoError(t, sm.Stop())
	}
}
