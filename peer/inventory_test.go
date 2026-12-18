// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package peer

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Isolate the relay queue from sockets. Preloading the channel lets us
// exercise entries that become known between enqueue and dispatch.
func inventoryPeer() *Peer {
	p := newPeerBase(&Config{TrickleInterval: time.Millisecond}, false)
	p.connected = 1
	p.versionKnown = true
	return p
}

func TestKnownInventoryByValue(t *testing.T) {
	for _, kind := range []wire.InvType{wire.InvTypeBlock, wire.InvTypeTx} {
		t.Run(kind.String(), func(t *testing.T) {
			p := inventoryPeer()
			h := chainhash.Hash{1}
			original := wire.NewInvVect(kind, &h)
			p.AddKnownInventory(original)
			p.QueueInventory(wire.NewInvVect(kind, &h))
			p.QueueInventory(wire.NewInvVect(kind|wire.InvWitnessFlag, &h))
			require.Empty(t, p.outputInvChan)

			// Reusing the caller's vector must not change the cache key.
			original.Hash[0]++
			queued := *original
			p.QueueInventory(original)
			original.Hash[0]++
			p.QueueInventory(wire.NewInvVect(wire.InvTypeFilteredBlock, &h))
			require.Len(t, p.outputInvChan, 2)
			require.Equal(t, queued, *<-p.outputInvChan)
			require.Equal(t, wire.InvTypeFilteredBlock, (<-p.outputInvChan).Type)
		})
	}
}

func TestKnownInventoryEviction(t *testing.T) {
	p := inventoryPeer()
	for i := uint32(0); i <= maxKnownInventory; i++ {
		var h chainhash.Hash
		binary.LittleEndian.PutUint32(h[:4], i)
		p.AddKnownInventory(wire.NewInvVect(wire.InvTypeTx, &h))
	}
	p.QueueInventory(wire.NewInvVect(wire.InvTypeTx, &chainhash.Hash{1}))
	require.Empty(t, p.outputInvChan)
	p.QueueInventory(wire.NewInvVect(wire.InvTypeTx, &chainhash.Hash{}))
	require.Len(t, p.outputInvChan, 1)
}

func TestInventoryRelayDeduplication(t *testing.T) {
	for _, kind := range []wire.InvType{
		wire.InvTypeBlock, wire.InvTypeWitnessBlock,
		wire.InvTypeTx, wire.InvTypeWitnessTx,
	} {
		t.Run(kind.String(), func(t *testing.T) {
			p := inventoryPeer()
			known, item, last := chainhash.Hash{1}, chainhash.Hash{2}, chainhash.Hash{3}
			p.QueueInventory(wire.NewInvVect(kind, &known))
			p.AddKnownInventory(wire.NewInvVect(kind, &known))
			p.QueueInventory(wire.NewInvVect(kind, &item))
			p.QueueInventory(wire.NewInvVect(kind^wire.InvWitnessFlag, &item))
			p.QueueInventory(wire.NewInvVect(kind, &last))
			go p.queueHandler()
			t.Cleanup(func() {
				close(p.quit)
				select {
				case <-p.queueQuit:
				case <-time.After(3 * time.Second):
					t.Fatal("relay queue did not stop")
				}
			})

			// The marker is queued last on the same FIFO. Both a single
			// trickle batch and separate immediate sends are valid.
			var got []wire.InvVect
			timeout := time.After(3 * time.Second)
			for len(got) == 0 || got[len(got)-1].Hash != last {
				select {
				case out := <-p.sendQueue:
					p.sendDoneQueue <- struct{}{}
					for _, iv := range out.msg.(*wire.MsgInv).InvList {
						got = append(got, *iv)
					}
				case <-timeout:
					t.Fatal("missing last inventory item")
				}
			}
			require.Equal(t, []wire.InvVect{{Type: kind, Hash: item}, {Type: kind, Hash: last}}, got)
		})
	}
}
