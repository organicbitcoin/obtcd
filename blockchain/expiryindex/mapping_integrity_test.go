// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestDisputedReapMapping(t *testing.T) {
	db, _, cleanup := newStatsTestIndex(t)
	defer cleanup()
	op := statsTestOutPoint("indexed", 2)
	unknown := statsTestOutPoint("unindexed", 3)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return putTxOutMapping(tx, &op, 120, 10)
	}))
	require.NoError(t, db.View(func(tx database.Tx) error {
		// Neither an unknown input nor a genuine out-of-order input
		// establishes local damage. Consensus can reject both as usual.
		require.NoError(t, checkDisputedMapping(tx, &unknown))
		return checkDisputedMapping(tx, &op)
	}))
	for _, name := range [][]byte{
		bktReapStrictCandidates, bktOutpoint2ReapStrict, bktExpiry2Outpoints, bktOutpoint2Expiry,
	} {
		t.Run(string(name), func(t *testing.T) {
			tx, err := db.Begin(true)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()
			bucket := tx.Metadata().Bucket(name)
			c := bucket.Cursor()
			require.True(t, c.First())
			require.NoError(t, bucket.Delete(c.Key()))
			require.Error(t, checkDisputedMapping(tx, &op))
			require.NoError(t, tx.Metadata().DeleteBucket(name))
			require.Error(t, checkDisputedMapping(tx, &op))
		})
	}
}

func TestStrictReverseMappingIntegrity(t *testing.T) {
	for _, action := range []string{"audit", "remove", "replace", "prefix", "extra reverse", "extra candidate", "wrong expiry"} {
		t.Run(action, func(t *testing.T) {
			db, idx, cleanup := newStatsTestIndex(t)
			defer cleanup()
			a, b := statsTestOutPoint("a", 3), statsTestOutPoint("b", 456)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := putTxOutMapping(tx, &a, 120, 10); err != nil {
					return err
				}
				if err := putTxOutMapping(tx, &b, 120, 20); err != nil {
					return err
				}
				reverse := tx.Metadata().Bucket(bktOutpoint2ReapStrict)
				forward := tx.Metadata().Bucket(bktReapStrictCandidates)
				aKey := append([]byte(nil), reverse.Get(encodeOutPoint(&a))...)
				bKey := append([]byte(nil), reverse.Get(encodeOutPoint(&b))...)
				switch action {
				case "extra reverse":
					other := statsTestOutPoint("extra", 3)
					return reverse.Put(encodeOutPoint(&other), aKey)
				case "extra candidate":
					key, err := encodeReapStrictCompositeKey(120, 12, &a)
					if err != nil {
						return err
					}
					return forward.Put(key, emptyIndexValue)
				case "wrong expiry":
					return tx.Metadata().Bucket(bktOutpoint2Expiry).Put(encodeOutPoint(&a), encodeExpiryKey(121))
				}
				// The two keys exist and all counts still balance.
				if err := reverse.Put(encodeOutPoint(&a), bKey); err != nil {
					return err
				}
				return reverse.Put(encodeOutPoint(&b), aKey)
			}))
			stats, err := idx.GetStats()
			require.NoError(t, err)
			require.Equal(t, 2, stats.TotalUTXOs)
			switch action {
			case "remove":
				err = db.Update(func(tx database.Tx) error { return idx.disconnectTxOut(tx, &a) })
			case "replace":
				err = db.Update(func(tx database.Tx) error { return putTxOutMapping(tx, &a, 121, 99) })
			case "prefix":
				_, err = idx.ReapPrefixCandidates(120, 1)
			default:
				_, err = idx.AuditStats()
			}
			require.Error(t, err)
			after, err := idx.GetStats()
			require.NoError(t, err)
			require.Equal(t, stats, after)
			rows, more, err := idx.ScanExpiringUTXOs(120, 120, 3, nil)
			require.NoError(t, err)
			require.False(t, more)
			require.Len(t, rows, 2)
		})
	}
}

func TestExpiryDisconnectInputIntegrity(t *testing.T) {
	for _, action := range []string{"extra journal", "future journal", "negative journal", "wrong output amount"} {
		t.Run(action, func(t *testing.T) {
			db, idx, cleanup := setupSafetyIndex(t)
			defer cleanup()
			block, spent, created := buildSafetyBlock(t, 12, chainhash.Hash{}, true, safetyTxSpec{
				prevOut: makeOutPoint(1, 0), outputAmounts: []int64{100, 200},
			})
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := idx.ConnectBlock(tx, block, spent); err != nil {
					return err
				}
				if action == "wrong output amount" {
					return idx.connectTxOut(tx, &created[1], block.Height(), 101)
				}
				return nil
			}))
			switch action {
			case "extra journal":
				spent = append(spent, blockchain.SpentTxOut{Height: 10})
			case "future journal":
				spent[0].Height = 13
			case "negative journal":
				spent[0].Height = -1
			}
			before, err := idx.GetAccumulatorSnapshot()
			require.NoError(t, err)
			rows := scanSafetyRows(t, idx)
			err = db.Update(func(tx database.Tx) error { return idx.DisconnectBlock(tx, block, spent) })
			require.Error(t, err)
			after, err := idx.GetAccumulatorSnapshot()
			require.NoError(t, err)
			require.Equal(t, before, after)
			require.Equal(t, rows, scanSafetyRows(t, idx))
			_, err = idx.AuditStats()
			require.NoError(t, err)
		})
	}
}

func TestMissingLiveAccumulator(t *testing.T) {
	db, idx, cleanup := setupSafetyIndex(t)
	defer cleanup()
	block, _, _ := buildSafetyBlock(t, 12, chainhash.Hash{}, true)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		if err := idx.ConnectBlock(tx, block, nil); err != nil {
			return err
		}
		return tx.Metadata().Bucket(bktExpiryMeta).Delete(keyAccumulatorState)
	}))
	_, err := idx.GetAccumulatorSnapshot()
	require.Error(t, err)
	next, _, _ := buildSafetyBlock(t, 13, *block.Hash(), true)
	require.Error(t, db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, next, nil) }))
	require.Error(t, db.Update(func(tx database.Tx) error { return idx.DisconnectBlock(tx, block, nil) }))
	stats, err := idx.GetStats()
	require.NoError(t, err)
	require.Equal(t, block.Height(), stats.TipHeight)
}

func TestSpendPartialExpiryMapping(t *testing.T) {
	db, idx, cleanup := setupSafetyIndex(t)
	defer cleanup()
	parent, _, created := buildSafetyBlock(t, 12, chainhash.Hash{}, false,
		safetyTxSpec{prevOut: makeOutPoint(1, 0), outputAmounts: []int64{100, 200}})
	require.NoError(t, db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, parent, nil) }))
	complete := readExpiryRecords(t, db)
	parentSnapshot, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	key := encodeOutPoint(&created[1])
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().Bucket(bktOutpoint2Expiry).Delete(key)
	}))
	before := readExpiryRecords(t, db)
	child, spent, _ := buildSafetyBlock(t, 13, *parent.Hash(), true,
		safetyTxSpec{prevOut: created[0], stxoHeight: 12, stxoAmount: 100, outputAmounts: []int64{90}},
		safetyTxSpec{prevOut: created[1], stxoHeight: 12, stxoAmount: 200, outputAmounts: []int64{180}})
	apply := func(tx database.Tx) error { return idx.ConnectBlock(tx, child, spent) }
	require.ErrorContains(t, db.Update(apply), "inconsistent expiry mapping")
	require.Equal(t, before, readExpiryRecords(t, db))
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().Bucket(bktOutpoint2Expiry).Put(key, []byte(complete[string(bktOutpoint2Expiry)][string(key)]))
	}))
	require.NoError(t, db.Update(apply))
	stats, err := idx.AuditStats()
	require.NoError(t, err)
	require.Equal(t, 3, stats.TotalUTXOs)
	require.NoError(t, db.Update(func(tx database.Tx) error { return idx.DisconnectBlock(tx, child, spent) }))
	// Successful inverse updates restore the published snapshot. Only
	// the failed transaction above must preserve the internal bytes.
	snapshot, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, parentSnapshot, snapshot)
	restored := readExpiryRecords(t, db)
	for _, records := range []map[string]map[string]string{complete, restored} {
		delete(records[string(bktExpiryMeta)], string(keyAccumulatorState))
	}
	require.Equal(t, complete, restored)
}

func TestExpiryInsertPartialMapping(t *testing.T) {
	// Losing the primary outpoint row must not let a second insert
	// double-count an output or retain its previous strict candidate.
	for _, remaining := range [][]byte{bktOutpoint2ReapStrict, bktReapStrictCandidates, bktExpiry2Outpoints} {
		t.Run(string(remaining), func(t *testing.T) {
			db, idx, cleanup := newStatsTestIndex(t)
			defer cleanup()
			op := statsTestOutPoint("remaining", 1)
			put := func(tx database.Tx) error { return putTxOutMapping(tx, &op, 150, 99) }
			require.NoError(t, db.Update(put))
			require.NoError(t, db.Update(func(tx database.Tx) error {
				for _, name := range expiryDataBuckets {
					if string(name) == string(remaining) {
						continue
					}
					b := tx.Metadata().Bucket(name)
					c := b.Cursor()
					if !c.First() {
						return fmt.Errorf("missing test row in %s", name)
					}
					if err := b.Delete(c.Key()); err != nil {
						return err
					}
				}
				return nil
			}))
			before := readExpiryRecords(t, db)
			require.ErrorContains(t, db.Update(put), "incomplete mapping")
			require.Equal(t, before, readExpiryRecords(t, db))
			require.NoError(t, ReindexExpiryIndex(db))
			require.NoError(t, db.Update(put))
			require.NoError(t, db.Update(put))
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, 1, stats.TotalUTXOs)
		})
	}
}

func TestReapPrefixExpiryMappings(t *testing.T) {
	for _, name := range [][]byte{bktOutpoint2Expiry, bktExpiry2Outpoints} {
		t.Run(string(name), func(t *testing.T) {
			db, idx, done := newStatsTestIndex(t)
			defer done()
			a, b := makeOutPoint(1, 0), makeOutPoint(2, 1)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := putTxOutMapping(tx, &a, 120, 1); err != nil {
					return err
				}
				if err := putTxOutMapping(tx, &b, 120, 2); err != nil {
					return err
				}
				if string(name) == string(bktOutpoint2Expiry) {
					return tx.Metadata().Bucket(name).Put(encodeOutPoint(&b), encodeExpiryKey(121))
				}
				return tx.Metadata().Bucket(name).Delete(encodeExpiryOutpointCompositeKey(120, &b))
			}))
			rows, err := idx.ReapPrefixCandidates(120, 1)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, a, rows[0].OutPoint)
			rows, err = idx.ReapPrefixCandidates(120, 2)
			require.ErrorContains(t, err, "inconsistent expiry mapping")
			require.Nil(t, rows)
			rows, err = idx.ReapPrefixCandidates(119, 2)
			require.NoError(t, err)
			require.Empty(t, rows)
		})
	}
}
