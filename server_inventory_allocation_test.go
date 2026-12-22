// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"slices"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/bloom"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Use distinct precomputed transaction identifiers. Descriptors are
// shared, while each call gets a fresh slice as returned by TxDescs.
func inventoryDescriptors(count int) []*mempool.TxDesc {
	items := make([]*mempool.TxDesc, count)
	for i := range items {
		tx := wire.NewMsgTx(1)
		tx.LockTime = uint32(i)
		d := new(mempool.TxDesc)
		d.Tx = btcutil.NewTx(tx)
		d.Tx.Hash()
		d.FeePerKB = int64(i)
		items[i] = d
	}
	return items
}

func TestMempoolInventoryWindow(t *testing.T) {
	items := inventoryDescriptors(wire.MaxInvPerMsg + 2)
	sp := newServerPeer(nil, false)
	for _, tc := range []struct {
		name              string
		count, skip, want int
	}{
		{"empty", 0, 0, 0},
		{"none match", 3, 3, 0},
		{"one match", 3, 2, 1},
		{"exact", wire.MaxInvPerMsg, 0, wire.MaxInvPerMsg},
		{"overflow", len(items), 0, wire.MaxInvPerMsg},
		{"filter before limit", len(items), 1, wire.MaxInvPerMsg},
		{"last only", len(items), len(items) - 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp.feeFilter = int64(tc.skip)
			got := sp.mempoolInventory(slices.Clone(items[:tc.count])).InvList
			require.Len(t, got, tc.want)
			for i, iv := range got {
				if iv.Type != wire.InvTypeTx || iv.Hash != *items[i+tc.skip].Tx.Hash() {
					t.Fatalf("item %d is out of order or incorrectly filtered", i)
				}
			}
		})
	}
}

func TestBlockInventorySnapshot(t *testing.T) {
	hashes := make([]chainhash.Hash, wire.MaxBlocksPerMsg)
	for i := range hashes {
		hashes[i] = chainhash.Hash{byte(i), byte(i >> 8)}
	}
	got := blockInventory(hashes)
	clear(hashes)
	require.Len(t, got.InvList, wire.MaxBlocksPerMsg)
	for i, item := range got.InvList {
		require.Equal(t, wire.InvTypeBlock, item.Type)
		require.Equal(t, chainhash.Hash{byte(i), byte(i >> 8)}, item.Hash)
	}
}

func BenchmarkServerInventory(b *testing.B) {
	for _, tc := range []struct {
		name        string
		count, skip int
	}{
		{"small", 10, 0},
		{"all", 10000, 0},
		{"sparse", 10000, 9900},
		{"excluded", 10000, 10000},
		{"limit", wire.MaxInvPerMsg + 1, 0},
	} {
		b.Run(tc.name, func(b *testing.B) {
			sp := newServerPeer(nil, false)
			sp.feeFilter = int64(tc.skip)
			items := inventoryDescriptors(tc.count)
			want := min(tc.count-tc.skip, wire.MaxInvPerMsg)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				got := sp.mempoolInventory(slices.Clone(items))
				if len(got.InvList) != want {
					b.Fatal("incorrect inventory length")
				}
			}
		})
	}
	b.Run("locator", func(b *testing.B) {
		items := make([]chainhash.Hash, wire.MaxBlocksPerMsg)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if len(blockInventory(items).InvList) != len(items) {
				b.Fatal("incorrect locator reply")
			}
		}
	})
}

// Matching a pushed value can add an outpoint to a bloom filter. A
// filtered-out transaction or one beyond the send window must not do so.
func TestInventoryFilterUpdateBoundary(t *testing.T) {
	key := []byte{2, 4, 6, 8}
	tx := wire.NewMsgTx(1)
	tx.AddTxOut(wire.NewTxOut(100, append([]byte{byte(len(key))}, key...)))
	target := new(mempool.TxDesc)
	target.Tx = btcutil.NewTx(tx)
	target.FeePerKB = 10
	outpoint := wire.OutPoint{Hash: *target.Tx.Hash()}
	filler := inventoryDescriptors(1)[0]
	filler.FeePerKB = 100
	for _, tc := range []struct {
		name   string
		before int
		fee    int64
		match  bool
	}{
		{"at fee threshold", 0, 10, true},
		{"below fee threshold", 0, 11, false},
		{"last slot", wire.MaxInvPerMsg - 1, 0, true},
		{"outside window", wire.MaxInvPerMsg, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := newServerPeer(nil, false)
			sp.filter = bloom.NewFilter(4, 42, 0.000001, wire.BloomUpdateAll)
			sp.filter.Add(key)
			sp.filter.Add(filler.Tx.Hash()[:])
			sp.feeFilter = tc.fee
			require.False(t, sp.filter.MatchesOutPoint(&outpoint))
			descs := make([]*mempool.TxDesc, tc.before+1)
			for i := range tc.before {
				descs[i] = filler
			}
			descs[tc.before] = target
			inv := sp.mempoolInventory(descs)
			want := tc.before
			if tc.match {
				want++
			}
			require.Len(t, inv.InvList, want)
			if tc.match {
				require.Equal(t, outpoint.Hash, inv.InvList[want-1].Hash)
			}
			require.Equal(t, tc.match, sp.filter.MatchesOutPoint(&outpoint))
		})
	}
}
