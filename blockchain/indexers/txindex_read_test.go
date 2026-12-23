// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package indexers

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestTxIndexCorruptRead(t *testing.T) {
	for _, row := range []string{"empty", "extra", "short", "zero size", "overflow", "reverse", "bucket", "by hash", "by ID"} {
		t.Run(row, func(t *testing.T) {
			db := createIndexersTestDB(t, &chaincfg.ObtcRegTestParams)
			idx := NewTxIndex(db)
			initIndexesAtTip(t, db, &chainhash.Hash{}, -1, idx)
			block := makeTestBlock(chainhash.Hash{}, 21, 0, makeCoinbaseTx(0, []byte{0x51}, 10))
			hash := block.Transactions()[0].Hash()
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := idx.ConnectBlock(tx, block, nil); err != nil {
					return err
				}
				meta := tx.Metadata()
				b := meta.Bucket(txIndexKey)
				data := bytes.Clone(b.Get(hash[:]))
				switch row {
				case "empty":
					data = []byte{}
				case "extra":
					data = append(data, 0)
				case "short":
					data = data[:11]
				case "zero size":
					clear(data[8:12])
				case "overflow":
					byteOrder.PutUint32(data[4:8], ^uint32(0))
				case "reverse":
					return meta.Bucket(idByHashIndexBucketName).Put(block.Hash()[:], []byte{2, 0, 0, 0})
				case "bucket":
					return meta.DeleteBucket(txIndexKey)
				case "by hash":
					return meta.DeleteBucket(idByHashIndexBucketName)
				case "by ID":
					return meta.DeleteBucket(hashByIDIndexBucketName)
				}
				return b.Put(hash[:], data)
			}))
			got, err := idx.TxBlockRegion(hash)
			var bad database.Error
			require.ErrorAs(t, err, &bad)
			require.Equal(t, database.ErrCorruption, bad.ErrorCode)
			require.Nil(t, got)
		})
	}
}

func TestTxIndexQueryWitnessAndExactRegion(t *testing.T) {
	db := createIndexersTestDB(t, &chaincfg.ObtcRegTestParams)
	idx := NewTxIndex(db)
	initIndexesAtTip(t, db, &chainhash.Hash{}, -1, idx)
	cb := makeCoinbaseTx(0, []byte{0x51}, 10)
	cb.TxIn[0].Witness = wire.TxWitness{make([]byte, 32)}
	block := makeTestBlock(chainhash.Hash{}, 21, 0, cb, makeSpendTx(chainhash.Hash{1}, 0, []byte{0x51}, 3))
	storeBlock(t, db, block)
	require.NoError(t, db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, block, nil) }))
	id := cb.TxHash()
	require.NotEqual(t, id, cb.WitnessHash())
	got, hash, err := idx.FetchTransaction(&id)
	require.NoError(t, err)
	require.Equal(t, *block.Hash(), *hash)
	require.Equal(t, cb.WitnessHash(), *got.WitnessHash())
	missing, where, err := idx.FetchTransaction(&chainhash.Hash{8})
	require.NoError(t, err)
	require.Nil(t, missing)
	require.Nil(t, where)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(txIndexKey)
		data := bytes.Clone(b.Get(id[:]))
		byteOrder.PutUint32(data[8:], byteOrder.Uint32(data[8:])+1)
		return b.Put(id[:], data)
	}))
	_, _, err = idx.FetchTransaction(&id)
	var bad database.Error
	require.ErrorAs(t, err, &bad)
	require.Equal(t, database.ErrCorruption, bad.ErrorCode)
}

func TestTransactionResumeLocations(t *testing.T) {
	db := createIndexersTestDB(t, &chaincfg.ObtcRegTestParams)
	idx := NewTxIndex(db)
	initIndexesAtTip(t, db, &chainhash.Hash{}, -1, idx)
	cb := makeCoinbaseTx(0, []byte{0x51}, 10)
	cb.TxIn[0].Witness = wire.TxWitness{make([]byte, 32)}
	spend := makeSpendTx(chainhash.Hash{1}, 0, []byte{0x51}, 3)
	block := makeTestBlock(chainhash.Hash{}, 21, 0, cb, spend)
	storeBlock(t, db, block)
	require.NoError(t, db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, block, nil) }))
	check := func(tx database.Tx) error { return idx.checkResumePoint(&resumeView{Tx: tx}, block.Hash()) }
	require.NoError(t, db.View(check))
	raw, err := block.Bytes()
	require.NoError(t, err)
	for _, incomplete := range [][]byte{raw[:len(raw)-1], append(bytes.Clone(raw), 0)} {
		require.True(t, database.IsCorruption(offlineBlockDB{db, incomplete}.View(check)))
	}
	hash := spend.TxHash()
	for _, name := range []string{"bucket", "missing", "block", "offset", "size", "extra"} {
		t.Run(name, func(t *testing.T) {
			tx, err := db.Begin(true)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()
			if name == "bucket" {
				require.NoError(t, tx.Metadata().DeleteBucket(txIndexKey))
				require.True(t, database.IsCorruption(check(tx)))
				return
			}
			b := tx.Metadata().Bucket(txIndexKey)
			entry := bytes.Clone(b.Get(hash[:]))
			original := bytes.Clone(entry)
			switch name {
			case "missing":
				require.NoError(t, b.Delete(hash[:]))
			case "block":
				entry[0]++
			case "offset":
				entry[4]++
			case "size":
				entry[8]++
			case "extra":
				entry = append(entry, 0)
			}
			if name != "missing" {
				require.NoError(t, b.Put(hash[:], entry))
			}
			require.True(t, database.IsCorruption(check(tx)))
			require.NoError(t, b.Put(hash[:], original))
			require.NoError(t, check(tx))
		})
	}
}
