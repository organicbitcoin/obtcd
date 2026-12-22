// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type recordingNotifier struct {
	*headerNotifier
	hashes []chainhash.Hash
}

func (n *recordingNotifier) RelayInventory(iv *wire.InvVect, _ interface{}) {
	n.hashes = append(n.hashes, iv.Hash)
}

// A library caller can reuse a live chain after replacing its sync manager.
// Only the current instance may relay blocks or update pool/fee state.
func TestSyncManagerNotificationLifetime(t *testing.T) {
	params := currentSyncParams()
	blocks := syncBlocks(t, params, 3)
	chain := createNetsyncTestChain(t, params)
	attach := func() (*SyncManager, *recordingNotifier) {
		sm, err := New(&Config{Chain: chain, ChainParams: params, MaxPeers: 1})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sm.Stop()) })
		_, notifications := newReorgPool(sm, func() int32 { return chain.BestSnapshot().Height })
		n := &recordingNotifier{headerNotifier: &headerNotifier{notifications}}
		sm.peerNotifier = n
		return sm, n
	}
	connect := func(i int) {
		t.Helper()
		main, orphan, err := chain.ProcessBlock(blocks[i], blockchain.BFNone)
		require.NoError(t, err)
		require.True(t, main)
		require.False(t, orphan)
	}
	first, old := attach()
	first.Start()
	connect(0)
	require.Equal(t, []chainhash.Hash{*blocks[0].Hash()}, old.hashes)
	require.NoError(t, first.Stop())
	unstarted, unused := attach()
	require.NoError(t, unstarted.Stop())
	second, active := attach()
	second.Start()
	connect(1)
	require.NoError(t, second.Stop())
	connect(2)
	require.Equal(t, []chainhash.Hash{*blocks[1].Hash()}, active.hashes)
	require.Empty(t, unused.hashes)
	require.Equal(t, []chainhash.Hash{*blocks[0].Hash()}, old.hashes)
}

type gatedNotifier struct {
	*headerNotifier
	entered chan struct{}
	release chan struct{}
}

func (n *gatedNotifier) RelayInventory(*wire.InvVect, interface{}) {
	close(n.entered)
	<-n.release
}

func TestStopDuringExternalChainNotification(t *testing.T) {
	params := currentSyncParams()
	chain := createNetsyncTestChain(t, params)
	blocks := syncBlocks(t, params, 1)
	sm, err := New(&Config{Chain: chain, ChainParams: params, MaxPeers: 1})
	require.NoError(t, err)
	_, notifications := newReorgPool(sm, func() int32 { return chain.BestSnapshot().Height })
	n := &gatedNotifier{
		headerNotifier: &headerNotifier{notifications},
		entered:        make(chan struct{}), release: make(chan struct{}),
	}
	sm.peerNotifier = n
	unblock := sync.OnceFunc(func() { close(n.release) })
	t.Cleanup(func() { unblock(); require.NoError(t, sm.Stop()) })
	// Process a block directly on the shared chain, outside the
	// manager's worker group.
	processed := make(chan error, 1)
	go func() {
		_, _, err := chain.ProcessBlock(blocks[0], blockchain.BFNone)
		processed <- err
	}()
	select {
	case <-n.entered:
	case err := <-processed:
		t.Fatalf("notification missing: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("notification not started")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- sm.Stop() }()
	<-sm.quit
	select {
	case err := <-stopped:
		t.Fatalf("Stop returned during notification: %v", err)
	case <-time.After(10 * time.Millisecond):
	}
	unblock()
	for _, result := range []<-chan error{processed, stopped} {
		select {
		case err := <-result:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("shutdown remained blocked")
		}
	}
}
