//go:build rpctest

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpctest

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

// Use real filtered notifications for a branch containing the first REAP.
// The wallet and node must agree both before and after the replacement.
func TestWalletReorgNotifications(t *testing.T) {
	h, err := New(&chaincfg.ObtcRegTestParams, nil, []string{"--expiryindex"}, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.TearDown()) })
	require.NoError(t, h.SetUp(true, 43))

	waitForTip := func(want int32) {
		t.Helper()
		height, err := h.Client.GetBlockCount()
		require.NoError(t, err)
		require.EqualValues(t, want, height)
		require.Eventually(t, func() bool {
			return h.wallet.SyncedHeight() == want
		}, 5*time.Second, 10*time.Millisecond)
		require.NoError(t, h.waitForWallet(5*time.Second))
		tip, err := h.Client.GetBestBlockHash()
		require.NoError(t, err)
		require.True(t, h.wallet.syncedThrough(want, tip))
	}

	waitForTip(143)
	before := h.ConfirmedBalance()
	require.Positive(t, before)
	hashes, err := h.Client.Generate(3)
	require.NoError(t, err)
	require.Len(t, hashes, 3)
	waitForTip(146)
	after := h.ConfirmedBalance()
	require.NoError(t, h.Client.InvalidateBlock(hashes[0]))
	waitForTip(143)
	require.Equal(t, before, h.ConfirmedBalance())
	require.NoError(t, h.Client.ReconsiderBlock(hashes[0]))
	waitForTip(146)
	require.Equal(t, after, h.ConfirmedBalance())
}
