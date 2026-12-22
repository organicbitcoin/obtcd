// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// Fail one named operation inside an otherwise real ffldb transaction.
// The same wrapper is used for retries with the fault disabled.
type recordFaultDB struct {
	database.DB
	fail string
}

type recordFaultTx struct {
	database.Tx
	db *recordFaultDB
}

type recordBucket = database.Bucket

type recordFaultBucket struct {
	recordBucket
	db   *recordFaultDB
	name string
}

func (db *recordFaultDB) Update(fn func(database.Tx) error) error {
	return db.DB.Update(func(tx database.Tx) error {
		return fn(recordFaultTx{tx, db})
	})
}

func (tx recordFaultTx) StoreBlock(block *btcutil.Block) error {
	if tx.db.fail == "store block" {
		return errTestIndexAbort
	}
	return tx.Tx.StoreBlock(block)
}

func (tx recordFaultTx) Metadata() database.Bucket {
	return recordFaultBucket{recordBucket: tx.Tx.Metadata(), db: tx.db}
}

func (b recordFaultBucket) CreateBucket(key []byte) (database.Bucket, error) {
	if b.db.fail == "create "+string(key) {
		return nil, errTestIndexAbort
	}
	return b.recordBucket.CreateBucket(key)
}

func (b recordFaultBucket) Bucket(key []byte) database.Bucket {
	child := b.recordBucket.Bucket(key)
	if child == nil {
		return nil
	}
	return recordFaultBucket{child, b.db, string(key)}
}

func (b recordFaultBucket) Put(key, value []byte) error {
	name := b.name
	if name == "" {
		name = string(key)
	}
	if b.db.fail == "put "+name {
		return errTestIndexAbort
	}
	return b.recordBucket.Put(key, value)
}

func TestGenesisRecordRollback(t *testing.T) {
	buckets := [][]byte{blockIndexBucketName, hashIndexBucketName, heightIndexBucketName,
		spendJournalBucketName, utxoSetBucketName}
	failures := []string{"store block"}
	for _, k := range buckets {
		failures = append(failures, "create "+string(k))
	}
	for _, k := range [][]byte{blockIndexBucketName, hashIndexBucketName, heightIndexBucketName,
		utxoSetVersionKeyName, spendJournalVersionKeyName, chainStateKeyName} {
		failures = append(failures, "put "+string(k))
	}
	for _, failure := range failures {
		t.Run(failure, func(t *testing.T) {
			p := chaincfg.ObtcRegTestParams
			db := &recordFaultDB{deploymentTestDB(t, &p), failure}
			chain := &BlockChain{db: db, chainParams: &p,
				bestChain: newChainView(nil), index: newBlockIndex(db, &p)}
			require.ErrorIs(t, chain.initChainState(nil), errTestIndexAbort)
			require.Nil(t, chain.bestChain.Tip())
			require.Nil(t, chain.stateSnapshot)
			require.False(t, chain.index.HaveBlock(p.GenesisHash))
			require.NoError(t, db.View(func(tx database.Tx) error {
				require.False(t, HasChainState(tx))
				for _, k := range buckets {
					require.Nil(t, tx.Metadata().Bucket(k))
				}
				stored, err := tx.HasBlock(p.GenesisHash)
				require.False(t, stored)
				return err
			}))

			db.fail = ""
			require.NoError(t, chain.initChainState(nil))
			assertBestRecord(t, chain)
			loaded, err := New(&Config{DB: db, ChainParams: &p,
				TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
			require.NoError(t, err)
			require.Equal(t, *p.GenesisHash, loaded.BestSnapshot().Hash)
			assertBestRecord(t, loaded)
		})
	}
}
