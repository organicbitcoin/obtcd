// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"bytes"
	"strconv"
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Signal normal shutdown immediately after a particular UTXO read. Count
// only reads in the coin table, independently of other recovery metadata.
type stopCoinReadDB struct {
	database.DB
	at, reads int
	stop      chan struct{}
}

type stopCoinReadTx struct {
	database.Tx
	db *stopCoinReadDB
}

type coinBucket = database.Bucket
type stopCoinReadBucket struct {
	coinBucket
	db *stopCoinReadDB
}

func (db *stopCoinReadDB) View(fn func(database.Tx) error) error {
	return db.DB.View(func(tx database.Tx) error {
		return fn(stopCoinReadTx{tx, db})
	})
}

func (tx stopCoinReadTx) Metadata() database.Bucket {
	return stopCoinReadBucket{tx.Tx.Metadata(), tx.db}
}

func (b stopCoinReadBucket) Bucket(key []byte) database.Bucket {
	bucket := b.coinBucket.Bucket(key)
	if bucket == nil || !bytes.Equal(key, utxoSetBucketName) {
		return bucket
	}
	return stopCoinReadValues{bucket, b.db}
}

type stopCoinReadValues struct {
	coinBucket
	db *stopCoinReadDB
}

func (b stopCoinReadValues) Get(key []byte) []byte {
	value := b.coinBucket.Get(key)
	b.db.reads++
	if b.db.reads == b.db.at {
		close(b.db.stop)
	}
	return value
}

func TestUtxoReadBatchInterrupt(t *testing.T) {
	const n = 64
	base := syntheticUTXODatabase(t, n)
	ops := make([]wire.OutPoint, n+1)
	for i := range ops {
		ops[i].Index = uint32(i)
	}

	for _, at := range []int{0, 1, n / 2, n, n + 1} {
		t.Run(strconv.Itoa(at), func(t *testing.T) {
			db := &stopCoinReadDB{DB: base, at: at, stop: make(chan struct{})}
			cache := newUtxoCache(db, 1<<20)
			if at == 0 {
				close(db.stop)
			}
			got, err := cache.fetchEntriesInterruptible(ops, db.stop)
			require.ErrorIs(t, err, ErrInterruptRequested)
			require.Nil(t, got)
			require.Equal(t, at, db.reads)
			require.Zero(t, cache.cachedEntries.length())
			require.Zero(t, cache.totalEntryMemory)

			cache.db = base
			got, err = cache.fetchEntries(ops)
			require.NoError(t, err)
			require.Len(t, got, n+1)
			for i := 0; i < n; i++ {
				require.Equal(t, int64(i+1), got[i].Amount())
			}
			require.Nil(t, got[n])
			// A fully warm cache must also honor a pending shutdown.
			got, err = cache.fetchEntriesInterruptible(ops, db.stop)
			require.ErrorIs(t, err, ErrInterruptRequested)
			require.Nil(t, got)
			require.Equal(t, n+1, cache.cachedEntries.length())
		})
	}
}
