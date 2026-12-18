// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package peer

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestSyncRequestLocator(t *testing.T) {
	for _, kind := range []string{"getblocks", "getheaders"} {
		t.Run(kind, func(t *testing.T) {
			for _, event := range []string{
				"ancestor", "reuse-locator", "reuse-stop", "empty",
				"limit", "missing-hash", "concurrent",
			} {
				t.Run(event, func(t *testing.T) {
					checkLocatorRequest(t, kind, event)
				})
			}
		})
	}
}

func checkLocatorRequest(t *testing.T, kind, event string) {
	t.Helper()
	p := inventoryPeer()
	send := p.PushGetBlocksMsg
	if kind == "getheaders" {
		send = p.PushGetHeadersMsg
	}
	tip, middle := chainhash.Hash{1}, chainhash.Hash{2}
	anchor, stop := chainhash.Hash{3}, chainhash.Hash{4}
	locator := []*chainhash.Hash{&tip, &middle, &anchor}

	if event == "concurrent" {
		const workers = 16
		start := make(chan struct{})
		results := make(chan error, workers)
		for range workers {
			go func() {
				<-start
				results <- send(locator, &stop)
			}()
		}
		close(start)
		for range workers {
			require.NoError(t, <-results)
		}
		require.Len(t, p.outputQueue, 1)
		return
	}

	require.NoError(t, send(locator, &stop))
	require.Len(t, p.outputQueue, 1)
	switch event {
	case "ancestor":
		// Identical endpoints can still describe different ancestry.
		other := chainhash.Hash{9}
		require.NoError(t, send([]*chainhash.Hash{&tip, &other, &anchor}, &stop))
	case "reuse-locator":
		tip[0]++
		middle[0]++
		require.NoError(t, send(locator, &stop))
	case "reuse-stop":
		stop[0]++
		require.NoError(t, send(locator, &stop))
	case "empty":
		require.NoError(t, send(nil, &stop))
		require.NoError(t, send(nil, &stop))
		require.Len(t, p.outputQueue, 3)
		return
	case "missing-hash":
		require.Error(t, send(locator, nil))
		require.Error(t, send([]*chainhash.Hash{&tip, nil}, &stop))
		require.NoError(t, send(locator, &stop))
		require.Len(t, p.outputQueue, 1)
		return
	case "limit":
		hashes := make([]*chainhash.Hash, wire.MaxBlockLocatorsPerMsg+1)
		for i := range hashes {
			hashes[i] = &tip
		}
		require.Error(t, send(hashes, &stop))
		// Rejected requests do not replace the previous valid entry.
		require.NoError(t, send(locator, &stop))
		require.Len(t, p.outputQueue, 1)
		require.NoError(t, send(hashes[:wire.MaxBlockLocatorsPerMsg], &stop))
	}
	require.Len(t, p.outputQueue, 2)

	// The queued request must keep its original hashes even when
	// the caller reuses the same variables for a later request.
	var got []*chainhash.Hash
	var end chainhash.Hash
	switch first := (<-p.outputQueue).msg.(type) {
	case *wire.MsgGetBlocks:
		got, end = first.BlockLocatorHashes, first.HashStop
	case *wire.MsgGetHeaders:
		got, end = first.BlockLocatorHashes, first.HashStop
	}
	require.Equal(t, []*chainhash.Hash{{1}, {2}, {3}}, got)
	require.Equal(t, chainhash.Hash{4}, end)
}

// Starting a new sync round must permit the same locator once without
// losing relay history or suppressing a request with a different stop.
func TestSyncRequestHistory(t *testing.T) {
	p := inventoryPeer()
	start, stop := chainhash.Hash{1}, chainhash.Hash{2}
	inv := wire.NewInvVect(wire.InvTypeBlock, &start)
	p.AddKnownInventory(inv)
	locator := []*chainhash.Hash{&start}
	send := func(end *chainhash.Hash) {
		t.Helper()
		require.NoError(t, p.PushGetBlocksMsg(locator, end))
		require.NoError(t, p.PushGetHeadersMsg(locator, end))
	}
	for i := 0; i < 2; i++ {
		send(&stop)
		send(&stop)
		require.Len(t, p.outputQueue, 2)
		require.IsType(t, (*wire.MsgGetBlocks)(nil), (<-p.outputQueue).msg)
		require.IsType(t, (*wire.MsgGetHeaders)(nil), (<-p.outputQueue).msg)
		if i == 0 {
			p.ResetSyncRequestHistory()
			p.QueueInventory(inv)
			require.Empty(t, p.outputInvChan)
		}
	}
	send(&chainhash.Hash{3})
	require.Len(t, p.outputQueue, 2)
}
