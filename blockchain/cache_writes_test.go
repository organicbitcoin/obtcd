// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type cacheWriteTx struct {
	database.Tx
	writes *cacheWriteBucket
}
type cacheBucket = database.Bucket
type cacheWriteBucket struct {
	cacheBucket
	deletes, puts [][]byte
}

func (tx cacheWriteTx) Metadata() database.Bucket { return tx.writes }
func (b *cacheWriteBucket) Bucket(name []byte) database.Bucket {
	if bytes.Equal(name, utxoSetBucketName) {
		return &tracedCoins{b.cacheBucket.Bucket(name), b}
	}
	return b.cacheBucket.Bucket(name)
}

type tracedCoins struct {
	cacheBucket
	writes *cacheWriteBucket
}

func (b *tracedCoins) Delete(k []byte) error {
	b.writes.deletes = append(b.writes.deletes, bytes.Clone(k))
	return b.cacheBucket.Delete(k)
}
func (b *tracedCoins) Put(k, v []byte) error {
	b.writes.puts = append(b.writes.puts, bytes.Clone(k))
	return b.cacheBucket.Put(k, v)
}

// A negative cache entry remembers a failed lookup, not a pending deletion.
func TestUtxoCacheFlushChangedRowsOnly(t *testing.T) {
	db := syntheticUTXODatabase(t, 2)
	s := newUtxoCache(db, 1<<20)
	ops := make([]wire.OutPoint, 128)
	for i := range ops {
		ops[i].Index = uint32(i)
	}
	entries, err := s.fetchEntries(ops)
	require.NoError(t, err)
	require.NotNil(t, entries[0])
	require.NotNil(t, entries[1])
	require.Nil(t, entries[2])
	require.Equal(t, len(ops), s.cachedEntries.length())
	require.NoError(t, s.addTxIn(&wire.TxIn{PreviousOutPoint: ops[1]}, nil))
	require.NoError(t, s.addTxOut(ops[2], wire.NewTxOut(42, []byte{0x51}), false, 2))
	state := &BestState{Hash: chainhash.Hash{3}, Height: 2}
	writes := new(cacheWriteBucket)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		writes.cacheBucket = tx.Metadata()
		return s.writeCache(cacheWriteTx{tx, writes}, state)
	}))
	s.finishFlush(state)
	require.Len(t, writes.deletes, 1)
	require.Len(t, writes.puts, 1)
	require.Equal(t, [][]byte{*outpointKey(ops[1])}, writes.deletes)
	require.Equal(t, [][]byte{*outpointKey(ops[2])}, writes.puts)
	entries, err = s.fetchEntries(ops)
	require.NoError(t, err)
	require.EqualValues(t, 1, entries[0].Amount())
	require.Nil(t, entries[1])
	require.EqualValues(t, 42, entries[2].Amount())
}
