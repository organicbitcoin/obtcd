// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"math"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestUTXOByHashLookup(t *testing.T) {
	db := syntheticUTXODatabase(t, 0)
	hash := chainhash.Hash{44}
	for _, index := range []uint32{0, 1, 127, 128, 16511, 16512, math.MaxUint32} {
		op := wire.OutPoint{Hash: hash, Index: index}
		want := NewUtxoEntry(wire.NewTxOut(int64(index)+1, []byte{0x51}), 719, true)
		require.NoError(t, db.Update(func(tx database.Tx) error {
			return dbPutUtxoEntry(tx.Metadata().Bucket(utxoSetBucketName), op, want)
		}))
		require.NoError(t, db.View(func(tx database.Tx) error {
			for _, absent := range []chainhash.Hash{{43}, {45}} {
				missing, err := dbFetchUtxoEntryByHash(tx, &absent)
				require.NoError(t, err)
				require.Nil(t, missing)
			}
			got, err := dbFetchUtxoEntryByHash(tx, &hash)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.Equal(t, want.Amount(), got.Amount())
			require.Equal(t, want.BlockHeight(), got.BlockHeight())
			require.Equal(t, want.IsCoinBase(), got.IsCoinBase())
			return nil
		}))
		require.NoError(t, db.Update(func(tx database.Tx) error {
			k := outpointKey(op)
			defer recycleOutpointKey(k)
			return tx.Metadata().Bucket(utxoSetBucketName).Delete(*k)
		}))
	}
}

func TestUTXOByHashIntegrity(t *testing.T) {
	hash := chainhash.Hash{7}
	valid := []byte{2, 0, 6}
	for _, tc := range []struct {
		name         string
		index, value []byte
	}{
		{"incomplete index", []byte{0x80}, valid},
		{"trailing index", []byte{1, 2}, valid},
		{"overflow index", encodedDBValue(math.MaxUint32 + 1), valid},
		{"long index", make([]byte, 6), valid},
		{"missing amount", []byte{1}, []byte{2}},
		{"trailing data", []byte{0}, append(valid, 0)},
		{"missing bucket", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := syntheticUTXODatabase(t, 0)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if tc.index == nil {
					return tx.Metadata().DeleteBucket(utxoSetBucketName)
				}
				return tx.Metadata().Bucket(utxoSetBucketName).Put(append(hash[:], tc.index...), tc.value)
			}))
			var entry *UtxoEntry
			err := db.View(func(tx database.Tx) error {
				var err error
				entry, err = dbFetchUtxoEntryByHash(tx, &hash)
				return err
			})
			var dbErr database.Error
			require.ErrorAs(t, err, &dbErr)
			require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
			require.Nil(t, entry)
		})
	}
}
