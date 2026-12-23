// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestOfflineForkHeaders(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	genesis := btcutil.NewBlock(p.GenesisBlock)
	main := branchBlocks(t, chain, genesis, 4, 1)
	side := branchBlocks(t, chain, main[0], 2, 2)
	db := chain.db
	for h, b := range append([]*btcutil.Block{genesis}, main...) {
		got, err := HeaderByHeightFromDB(db, int32(h))
		require.NoError(t, err)
		require.Equal(t, *b.Hash(), got.BlockHash())
		require.NoError(t, VerifyForkAnchor(db, int32(h), *b.Hash(), p.PowLimitBits))
	}
	require.ErrorContains(t, VerifyForkAnchor(db, 2, *side[0].Hash(), p.PowLimitBits), "fork anchor mismatch")
	for _, failure := range []string{"missing row", "truncated", "wrong header", "invalid status", "missing tip", "different tip"} {
		t.Run(failure, func(t *testing.T) {
			// Restore the changed record so all cases use the same active chain.
			var bucket, key, previous []byte
			require.NoError(t, db.Update(func(tx database.Tx) error {
				bucket = blockIndexBucketName
				key = blockIndexKey(main[1].Hash(), 2)
				if failure == "missing tip" || failure == "different tip" {
					bucket = heightIndexBucketName
					key = binary.LittleEndian.AppendUint32(nil, 4)
				}
				index := tx.Metadata().Bucket(bucket)
				previous = bytes.Clone(index.Get(key))
				changed := bytes.Clone(previous)
				switch failure {
				case "missing row", "missing tip":
					return index.Delete(key)
				case "truncated":
					changed = changed[:len(changed)-1]
				case "wrong header":
					changed = index.Get(blockIndexKey(side[0].Hash(), 2))
				case "invalid status":
					changed[len(changed)-1] = byte(statusValidateFailed)
				case "different tip":
					changed = side[1].Hash()[:]
				}
				return index.Put(key, changed)
			}))
			defer func() {
				require.NoError(t, db.Update(func(tx database.Tx) error {
					return tx.Metadata().Bucket(bucket).Put(key, previous)
				}))
			}()
			err := VerifyForkAnchor(db, 1, *main[0].Hash(), p.PowLimitBits)
			if failure == "missing tip" {
				require.ErrorContains(t, err, "read tip")
				return
			}
			var dbErr database.Error
			require.ErrorAs(t, err, &dbErr)
			require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
		})
	}
	// A database predating blockheaderidx can still read intact bodies.
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().DeleteBucket(blockIndexBucketName)
	}))
	require.NoError(t, VerifyForkAnchor(db, 1, *main[0].Hash(), p.PowLimitBits))
	_, err := HeaderByHeightFromDB(db, 6)
	require.Error(t, err)
	require.ErrorContains(t, VerifyForkAnchor(db, 5, chainhash.Hash{}, p.PowLimitBits), "below fork anchor")
}

func TestOfflineForkMappings(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 4, 1)
	db := chain.db
	check := func(t *testing.T, err error) {
		t.Helper()
		var dbErr database.Error
		require.ErrorAs(t, err, &dbErr)
		require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
	}
	for _, tc := range []struct {
		name   string
		height int32
	}{
		{"anchor", 1}, {"first", 2}, {"tip", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.height
			hash := blocks[h-1].Hash()
			for _, row := range [][]byte{nil, binary.LittleEndian.AppendUint32(nil, uint32(h+1)), {0}} {
				require.NoError(t, db.Update(func(tx database.Tx) error {
					idx := tx.Metadata().Bucket(hashIndexBucketName)
					if row == nil {
						return idx.Delete(hash[:])
					}
					return idx.Put(hash[:], row)
				}))
				got, err := HashByHeightFromDB(db, h)
				check(t, err)
				require.Nil(t, got)
				header, err := HeaderByHeightFromDB(db, h)
				check(t, err)
				require.Nil(t, header)
				check(t, VerifyForkAnchor(db, 1, *blocks[0].Hash(), p.PowLimitBits))
			}
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return dbPutBlockIndex(tx, hash, h)
			}))
			require.NoError(t, VerifyForkAnchor(db, 1, *blocks[0].Hash(), p.PowLimitBits))
		})
	}
}
