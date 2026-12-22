// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package peer

import (
	"encoding/binary"
	"strconv"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func inventoryBatch(size int) []*wire.InvVect {
	items := make([]*wire.InvVect, 0, size)
	for i := range size {
		var h chainhash.Hash
		binary.LittleEndian.PutUint32(h[:4], uint32(i))
		items = append(items, wire.NewInvVect(wire.InvTypeTx, &h))
	}
	return items
}

// An immediate block at the end of the FIFO confirms every preceding
// transaction is queued before the manual tick. No sockets or sleeps.
func flushInventory(t testing.TB, items []*wire.InvVect) []*wire.MsgInv {
	t.Helper()
	p := inventoryPeer()
	p.outputInvChan = make(chan *wire.InvVect, len(items)+1)
	for _, iv := range items {
		p.outputInvChan <- iv
	}
	p.outputInvChan <- wire.NewInvVect(wire.InvTypeBlock, &chainhash.Hash{})
	ticks := make(chan time.Time, 1)
	go p.queueMessages(ticks)
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	defer func() {
		p.Disconnect()
		select {
		case <-p.queueQuit:
		case <-timeout.C:
			t.Fatal("relay queue did not stop")
		}
	}()
	next := func() *wire.MsgInv {
		select {
		case out := <-p.sendQueue:
			p.sendDoneQueue <- struct{}{}
			return out.msg.(*wire.MsgInv)
		case <-timeout.C:
			t.Fatal("waiting for inventory relay")
		}
		return nil
	}
	marker := next()
	if len(marker.InvList) != 1 || marker.InvList[0].Type != wire.InvTypeBlock {
		t.Fatal("missing block marker")
	}
	ticks <- time.Now()
	var batches []*wire.MsgInv
	for remaining := len(items); remaining > 0; {
		batch := next()
		batches = append(batches, batch)
		remaining -= len(batch.InvList)
	}
	return batches
}

func TestInventoryBatchCapacity(t *testing.T) {
	for _, size := range []int{1, maxInvTrickleSize - 1, maxInvTrickleSize, maxInvTrickleSize + 1, 3*maxInvTrickleSize + 7} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			items := inventoryBatch(size)
			batches := flushInventory(t, items)
			require.Len(t, batches, (size+maxInvTrickleSize-1)/maxInvTrickleSize)
			for _, batch := range batches {
				n := min(len(items), maxInvTrickleSize)
				require.Equal(t, items[:n], batch.InvList)
				require.LessOrEqual(t, cap(batch.InvList), maxInvTrickleSize)
				items = items[n:]
			}
			require.Empty(t, items)
		})
	}
}

func BenchmarkInventoryBatch(b *testing.B) {
	for _, size := range []int{100, 1000, 10000} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			items := inventoryBatch(size)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				flushInventory(b, items)
			}
		})
	}
}
