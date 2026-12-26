//go:build rpctest

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpctest

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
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

// Exercise the harness with a real change filter and actual node notifications.
// A disconnected payment returns to the pool and keeps its input reserved.
func TestWalletPaymentRecovery(t *testing.T) {
	h, err := New(&chaincfg.ObtcRegTestParams, nil, []string{"--expiryindex"}, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.TearDown()) })
	require.NoError(t, h.SetUp(true, 1))
	before := h.ConfirmedBalance()
	require.Positive(t, before)

	addr, err := h.NewAddress()
	require.NoError(t, err)
	const rate = 10
	id, err := h.SendOutputs([]*wire.TxOut{newTestOutput(t, addr, 100_000)}, rate)
	require.NoError(t, err)
	require.Zero(t, h.ConfirmedBalance())
	pending, err := h.Client.GetRawTransaction(id)
	require.NoError(t, err)
	tx := pending.MsgTx()
	require.Len(t, tx.TxIn, 1)
	require.Len(t, tx.TxOut, 2)
	paid := btcutil.Amount(tx.TxOut[0].Value + tx.TxOut[1].Value)
	require.GreaterOrEqual(t, before-paid, btcutil.Amount(rate*tx.SerializeSize()))

	hashes, err := h.Client.Generate(1)
	require.NoError(t, err)
	require.Len(t, hashes, 1)
	check := func(height int32, confirmed bool) {
		t.Helper()
		require.Eventually(t, func() bool {
			return h.wallet.SyncedHeight() == height
		}, nodeSyncTimeout, 10*time.Millisecond)
		require.NoError(t, h.waitForWallet(nodeSyncTimeout))
		for i := range tx.TxOut {
			coin, err := h.Client.GetTxOut(id, uint32(i), false)
			require.NoError(t, err)
			if confirmed {
				require.NotNil(t, coin)
				require.EqualValues(t, 1, coin.Confirmations)
			} else {
				require.Nil(t, coin)
			}
		}
		pool, err := h.Client.GetRawMempool()
		require.NoError(t, err)
		if confirmed {
			require.Empty(t, pool)
			// A second coinbase of the same value just matured.
			require.Equal(t, before+paid, h.ConfirmedBalance())
		} else {
			require.Equal(t, []*chainhash.Hash{id}, pool)
			require.Zero(t, h.ConfirmedBalance())
		}
	}
	start := int32(h.ActiveNet.CoinbaseMaturity) + 1
	check(start+1, true)
	require.NoError(t, h.Client.InvalidateBlock(hashes[0]))
	check(start, false)
	require.NoError(t, h.Client.ReconsiderBlock(hashes[0]))
	check(start+1, true)
}
