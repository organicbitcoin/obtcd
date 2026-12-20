// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpctest

import (
	"os"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Sharing callback settings between two harnesses must not forward one
// node's notifications to the other node's wallet.
func TestHarnessWalletCallbacks(t *testing.T) {
	var connected, disconnected int
	handlers := &rpcclient.NotificationHandlers{
		OnFilteredBlockConnected: func(int32, *wire.BlockHeader, []*btcutil.Tx) {
			connected++
		},
		OnFilteredBlockDisconnected: func(int32, *wire.BlockHeader) {
			disconnected++
		},
	}
	newHarness := func() *Harness {
		// These tests invoke the callbacks directly without starting a node.
		h, err := New(&chaincfg.SimNetParams, handlers, nil, os.Args[0])
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, h.TearDown()) })
		return h
	}
	first, second := newHarness(), newHarness()
	second.handlers.OnFilteredBlockConnected(1, nil, nil)
	second.handlers.OnFilteredBlockDisconnected(1, nil)
	require.Equal(t, 1, connected)
	require.Equal(t, 1, disconnected)
	require.Empty(t, first.wallet.chainUpdates)
	require.Len(t, second.wallet.chainUpdates, 2)
	handlers.OnFilteredBlockConnected(2, nil, nil)
	require.Len(t, second.wallet.chainUpdates, 2)
}

func TestMemWalletDrainUpdates(t *testing.T) {
	w := newTestMemWallet(t, &chaincfg.ObtcRegTestParams)
	w.Start()
	w.Start()
	t.Cleanup(w.Stop)

	// Simulate a wallet call waiting for an RPC reply. Notification
	// ingestion must continue while the wallet lock is held.
	w.Lock()
	enqueued := make(chan struct{})
	go func() {
		for height := int32(1); height <= 300; height++ {
			w.IngestBlock(height, nil, nil)
		}
		for height := int32(300); height > 143; height-- {
			w.UnwindBlock(height, nil)
		}
		close(enqueued)
	}()
	select {
	case <-enqueued:
		w.Unlock()
	case <-time.After(5 * time.Second):
		w.Unlock()
		t.Fatal("notification callback blocked on the wallet")
	}
	w.Stop()
	require.EqualValues(t, 143, w.SyncedHeight())
	require.Len(t, w.reorgJournal, 143)
	require.Empty(t, w.chainUpdates)

	// Late callbacks and repeated stops must not create new work.
	w.IngestBlock(144, nil, nil)
	w.UnwindBlock(143, nil)
	w.Start()
	w.Stop()
	require.EqualValues(t, 143, w.SyncedHeight())
	require.Empty(t, w.chainUpdates)
}

func TestMemWalletConcurrentStop(t *testing.T) {
	w := newTestMemWallet(t, &chaincfg.SimNetParams)
	w.Start()
	w.IngestBlock(1, nil, nil)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := int32(2); i <= 100; i++ {
			w.IngestBlock(i, nil, nil)
		}
	}()
	go func() {
		defer wg.Done()
		w.Stop()
	}()
	w.Stop()
	wg.Wait()
	require.Empty(t, w.chainUpdates)
	require.Positive(t, w.SyncedHeight())
	require.Len(t, w.reorgJournal, int(w.SyncedHeight()))
}
