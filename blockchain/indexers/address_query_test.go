// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package indexers

import (
	"errors"
	"math"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestAddressLookupUsesCallerSnapshot(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	db := createIndexersTestDB(t, params)
	txi, addr := NewTxIndex(db), NewAddrIndex(db, params)
	initIndexesAtTip(t, db, &chainhash.Hash{}, -1, txi, addr)
	manager := NewManager(db, []Indexer{txi, addr})
	target, script := testAddressAndScript(t, params, 2)
	block := makeTestBlock(chainhash.Hash{}, 17, 0, makeCoinbaseTx(0, script, 100))
	check := func(tx database.Tx, want int) {
		t.Helper()
		rows, skip, err := addr.TxRegionsForAddress(tx, target, 0, 10, false)
		require.NoError(t, err)
		require.Zero(t, skip)
		require.Len(t, rows, want)
		if want > 0 {
			require.Equal(t, *block.Hash(), *rows[0].Hash)
		}
	}
	connect := func(tx database.Tx) error { return manager.ConnectBlock(tx, block, nil) }
	abort := errors.New("abort staged block")
	require.ErrorIs(t, db.Update(func(tx database.Tx) error {
		require.NoError(t, connect(tx))
		check(tx, 1)
		return abort
	}), abort)
	check(nil, 0)
	require.NoError(t, db.Update(connect))
	check(nil, 1)
	require.ErrorIs(t, db.Update(func(tx database.Tx) error {
		require.NoError(t, manager.DisconnectBlock(tx, block, nil))
		check(tx, 0)
		return abort
	}), abort)
	check(nil, 1)
	require.NoError(t, db.View(func(snapshot database.Tx) error {
		require.NoError(t, db.Update(func(tx database.Tx) error {
			return manager.DisconnectBlock(tx, block, nil)
		}))
		check(snapshot, 1)
		return nil
	}))
	check(nil, 0)
}

func addressTestBlock(id []byte) (*chainhash.Hash, error) {
	var h chainhash.Hash
	copy(h[:], id)
	return &h, nil
}

// Compare layered lookups to an independent flat list in both directions.
// Include skip+count values whose sum cannot be expressed as a uint32.
func TestAddressPagesMatchFlatHistory(t *testing.T) {
	b := &addrIndexBucket{levels: make(map[[levelKeySize]byte][]byte)}
	var key [addrKeySize]byte
	for n := uint32(0); n <= 260; n++ {
		if n > 0 {
			require.NoError(t, dbPutAddrIndexEntry(b, key, n, wire.TxLoc{TxStart: int(3 * n), TxLen: 2}))
		}
		if n > 20 && n%8 > 1 && n%8 < 7 {
			continue
		}
		for _, reverse := range []bool{false, true} {
			for _, skip := range []uint32{0, 1, 7, 8, 15, n / 2, n, n + 1, math.MaxUint32} {
				for _, limit := range []uint32{0, 1, 8, 17, math.MaxUint32} {
					rows, skipped, err := dbFetchAddrIndexEntries(b, key, skip, limit, reverse, addressTestBlock)
					require.NoError(t, err)
					require.Equal(t, min(skip, n), skipped)
					require.Len(t, rows, int(min(limit, n-skipped)))
					for i, row := range rows {
						want := skip + uint32(i) + 1
						if reverse {
							want = n - skip - uint32(i)
						}
						if byteOrder.Uint32(row.Hash[:4]) != want || row.Offset != 3*want || row.Len != 2 {
							t.Fatalf("wrong row %d in page n=%d skip=%d limit=%d reverse=%t", i, n, skip, limit, reverse)
						}
					}
				}
			}
		}
	}
}

func TestAddressIndexRejectsIncompleteHistory(t *testing.T) {
	var key [addrKeySize]byte
	for _, size := range []int{0, 1, txEntrySize - 1, txEntrySize + 1, txEntrySize*2 - 1} {
		b := &addrIndexBucket{levels: map[[levelKeySize]byte][]byte{keyForLevel(key, 0): make([]byte, size)}}
		_, _, err := dbFetchAddrIndexEntries(b, key, 0, 10, false, addressTestBlock)
		var bad database.Error
		require.ErrorAs(t, err, &bad)
		require.Equal(t, database.ErrCorruption, bad.ErrorCode)
		require.Error(t, dbPutAddrIndexEntry(b, key, 2, wire.TxLoc{TxStart: 81, TxLen: 99}))
		require.Error(t, dbRemoveAddrIndexEntries(b, key, 1))
	}
}

func TestAddressIndexRequiresCompleteJournal(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	db := createIndexersTestDB(t, params)
	txi, addr := NewTxIndex(db), NewAddrIndex(db, params)
	initIndexesAtTip(t, db, &chainhash.Hash{}, -1, txi, addr)
	_, script := testAddressAndScript(t, params, 0x71)
	block := makeTestBlock(chainhash.Hash{}, 7, 0, makeCoinbaseTx(0, script, 100), makeSpendTx(chainhash.Hash{3}, 0, script, 12))
	manager := NewManager(db, []Indexer{txi, addr})
	for _, spent := range [][]blockchain.SpentTxOut{nil, {{PkScript: script}, {PkScript: script}}} {
		require.Error(t, db.Update(func(tx database.Tx) error { return manager.ConnectBlock(tx, block, spent) }))
		assertIndexerTip(t, db, addr, &chainhash.Hash{}, -1)
	}
	good := []blockchain.SpentTxOut{{PkScript: script}}
	require.NoError(t, db.Update(func(tx database.Tx) error { return manager.ConnectBlock(tx, block, good) }))
	require.Error(t, db.Update(func(tx database.Tx) error { return manager.DisconnectBlock(tx, block, nil) }))
	assertIndexerTip(t, db, addr, block.Hash(), 0)
	require.NoError(t, db.Update(func(tx database.Tx) error { return manager.DisconnectBlock(tx, block, good) }))
}

func BenchmarkAddressPage(b *testing.B) {
	bucket := &addrIndexBucket{levels: make(map[[levelKeySize]byte][]byte)}
	var key [addrKeySize]byte
	for level := uint8(0); level < 14; level++ {
		data := make([]byte, (level0MaxEntries<<level)*txEntrySize)
		for j := 0; j < len(data); j += txEntrySize {
			putTxIndexEntry(data[j:], 1, wire.TxLoc{TxStart: 81, TxLen: 80})
		}
		bucket.levels[keyForLevel(key, level)] = data
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		page, _, err := dbFetchAddrIndexEntries(bucket, key, 100, 10, false, addressTestBlock)
		if err != nil || len(page) != 10 {
			b.Fatal("bad page", err)
		}
	}
}

func TestAddressTailSpansLevels(t *testing.T) {
	const blockID = 57
	var key [addrKeySize]byte
	for _, count := range []int{1, 8, 9, 17, 25, 129} {
		bucket := &addrIndexBucket{levels: make(map[[levelKeySize]byte][]byte)}
		var locs []wire.TxLoc
		entries := make(writeIndexData)
		// The preceding block's history fills the first level exactly.
		for i := range level0MaxEntries {
			require.NoError(t, dbPutAddrIndexEntry(bucket, key, blockID-1, wire.TxLoc{TxStart: 81 + i*80, TxLen: 80}))
		}
		for i := range count {
			loc := wire.TxLoc{TxStart: 82 + i*96, TxLen: 96}
			require.NoError(t, dbPutAddrIndexEntry(bucket, key, blockID, loc))
			entries[key] = append(entries[key], i)
			locs = append(locs, loc)
		}
		for _, id := range []uint32{blockID, 0} {
			require.NoError(t, checkAddressTail(bucket, entries, locs, id))
			locs[0].TxLen++
			require.True(t, database.IsCorruption(checkAddressTail(bucket, entries, locs, id)))
			locs[0].TxLen--
			entries[key] = entries[key][1:]
			require.True(t, database.IsCorruption(checkAddressTail(bucket, entries, locs, blockID)))
			entries[key] = append([]int{0}, entries[key]...)
		}
		require.NoError(t, dbRemoveAddrIndexEntries(bucket, key, count))
		require.True(t, database.IsCorruption(checkAddressTail(bucket, entries, locs, blockID)))
	}
}
