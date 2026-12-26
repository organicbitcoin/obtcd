// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package indexers

import (
	"errors"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

type dropDB struct {
	database.DB
	views, writes, badView, badWrite int
	fault                            error
}

func (d *dropDB) View(fn func(database.Tx) error) error {
	d.views++
	if d.views == d.badView {
		return d.fault
	}
	return d.DB.View(fn)
}
func (d *dropDB) Update(fn func(database.Tx) error) error {
	d.writes++
	return d.DB.Update(func(tx database.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		if d.writes == d.badWrite {
			return d.fault
		}
		return nil
	})
}

func dropFixture(t *testing.T, kind string) (*dropDB, Indexer, [][]byte) {
	t.Helper()
	params := &chaincfg.ObtcRegTestParams
	db := createIndexersTestDB(t, params)
	var idx Indexer
	var roots [][]byte
	switch kind {
	case "tx":
		idx = NewTxIndex(db)
		roots = [][]byte{txIndexKey, idByHashIndexBucketName, hashByIDIndexBucketName}
	case "filter":
		idx = NewCfIndex(db, params)
		roots = [][]byte{cfIndexParentBucketKey}
	case "address":
		idx = NewAddrIndex(db, params)
		roots = [][]byte{addrIndexKey}
	}
	initIndexesAtTip(t, db, &chainhash.Hash{44}, 5, idx)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		meta := tx.Metadata()
		for _, root := range roots {
			if err := meta.Bucket(root).Put([]byte("row"), []byte{1}); err != nil {
				return err
			}
		}
		if kind == "filter" {
			// Several siblings under a common non-root parent exercise
			// both byte ownership and slice growth during enumeration.
			b := meta.Bucket(idx.Key()).Bucket(cfIndexKeys[0])
			for _, name := range []string{"left", "right"} {
				n, err := b.CreateBucket([]byte(name))
				if err != nil {
					return err
				}
				for _, s := range []string{"child1", "child2"} {
					leaf, err := n.CreateBucket([]byte(s))
					if err != nil {
						return err
					}
					if err := leaf.Put([]byte("k"), []byte{2}); err != nil {
						return err
					}
				}
			}
		}
		other, err := meta.CreateBucket([]byte("unrelated"))
		if err != nil {
			return err
		}
		return other.Put([]byte("row"), []byte{77})
	}))
	return &dropDB{DB: db, fault: errors.New("simulated index storage error")}, idx, roots
}

func assertDropFinished(t *testing.T, db database.DB, idx Indexer, roots [][]byte) {
	t.Helper()
	require.NoError(t, db.View(func(tx database.Tx) error {
		m := tx.Metadata()
		for _, root := range roots {
			require.Nil(t, m.Bucket(root), string(root))
		}
		tips := m.Bucket(indexTipsBucketName)
		require.Nil(t, tips.Get(idx.Key()))
		require.Nil(t, tips.Get(indexDropKey(idx.Key())))
		require.False(t, CfIndexDropPending(tx))
		require.Equal(t, []byte{77}, m.Bucket([]byte("unrelated")).Get([]byte("row")))
		return nil
	}))
	require.NoError(t, dropIndex(db, idx.Key(), idx.Name(), nil))
	initIndexesAtTip(t, db, &chainhash.Hash{}, -1, idx)
}

func TestDropIndexRecoveryAfterEveryTransaction(t *testing.T) {
	for _, kind := range []string{"address", "tx", "filter"} {
		t.Run(kind, func(t *testing.T) {
			base, idx, roots := dropFixture(t, kind)
			require.NoError(t, dropIndex(base, idx.Key(), idx.Name(), nil))
			reads, writes := base.views, base.writes
			assertDropFinished(t, base, idx, roots)
			for i := 1; i <= reads+writes; i++ {
				t.Run(fmt.Sprint(i), func(t *testing.T) {
					db, idx, roots := dropFixture(t, kind)
					if i <= reads {
						db.badView = i
					} else {
						db.badWrite = i - reads
					}
					err := dropIndex(db, idx.Key(), idx.Name(), nil)
					require.ErrorIs(t, err, db.fault)
					// Before the marker commits, retry the explicit request.
					// Once it exists, recover via the startup path.
					if db.writes == 0 || db.badWrite == 1 {
						require.NoError(t, dropIndex(db.DB, idx.Key(), idx.Name(), nil))
					} else {
						require.NoError(t, db.DB.View(func(tx database.Tx) error {
							tips := tx.Metadata().Bucket(indexTipsBucketName)
							require.Equal(t, idx.Key(), tips.Get(indexDropKey(idx.Key())))
							require.Equal(t, kind == "filter", CfIndexDropPending(tx))
							require.NotNil(t, tips.Get(idx.Key()))
							return nil
						}))
						require.NoError(t, NewManager(db.DB, []Indexer{idx}).maybeFinishDrops(nil))
					}
					assertDropFinished(t, db.DB, idx, roots)
				})
			}
		})
	}
}

func TestDropIndexAlreadyInterrupted(t *testing.T) {
	db, idx, _ := dropFixture(t, "tx")
	stop := make(chan struct{})
	close(stop)
	require.ErrorIs(t, dropIndex(db, idx.Key(), idx.Name(), stop), blockchain.ErrInterruptRequested)
	require.Zero(t, db.writes)
	assertIndexerTip(t, db.DB, idx, &chainhash.Hash{44}, 5)
}

func TestDropIndexBatchesRemainBounded(t *testing.T) {
	for _, total := range []int{1, 2, 3, 7} {
		t.Run(fmt.Sprint(total), func(t *testing.T) {
			db, idx, _ := dropFixture(t, "address")
			require.NoError(t, db.DB.Update(func(tx database.Tx) error {
				b := tx.Metadata().Bucket(idx.Key())
				for i := 1; i < total; i++ {
					if err := b.Put([]byte{byte(i)}, []byte{1}); err != nil {
						return err
					}
				}
				return nil
			}))
			const batch = 2
			path := [][]byte{idx.Key()}
			if total >= batch {
				db.badWrite = 2
				require.ErrorIs(t, dropIndexBucket(db, path, batch, nil), db.fault)
				require.NoError(t, db.View(func(tx database.Tx) error {
					b := tx.Metadata().Bucket(idx.Key())
					require.NotNil(t, b)
					n := 0
					require.NoError(t, b.ForEach(func([]byte, []byte) error { n++; return nil }))
					require.Equal(t, total-batch, n)
					return nil
				}))
				db.badWrite = 0
			}
			require.NoError(t, dropIndexBucket(db, path, batch, nil))
			require.NoError(t, db.View(func(tx database.Tx) error {
				require.Nil(t, tx.Metadata().Bucket(idx.Key()))
				return nil
			}))
		})
	}
}

func TestDropIndexBadMarkerDoesNotClearData(t *testing.T) {
	db, idx, _ := dropFixture(t, "tx")
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().Bucket(indexTipsBucketName).Put(indexDropKey(idx.Key()), addrIndexKey)
	}))
	var damaged database.Error
	require.ErrorAs(t, NewManager(db, []Indexer{idx}).maybeFinishDrops(nil), &damaged)
	require.Equal(t, database.ErrCorruption, damaged.ErrorCode)
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.Equal(t, []byte{1}, tx.Metadata().Bucket(idx.Key()).Get([]byte("row")))
		return nil
	}))
}

func TestDropTxIndexMaintainsDependencies(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	db := createIndexersTestDB(t, params)
	tx, addr, cf := NewTxIndex(db), NewAddrIndex(db, params), NewCfIndex(db, params)
	tip := chainhash.Hash{33}
	initIndexesAtTip(t, db, &tip, 0, tx, addr, cf)
	require.NoError(t, DropTxIndex(db, nil))
	assertIndexerTip(t, db, cf, &tip, 0)
	require.NoError(t, db.View(func(tx database.Tx) error {
		for _, k := range [][]byte{txIndexKey, addrIndexKey, idByHashIndexBucketName, hashByIDIndexBucketName} {
			require.Nil(t, tx.Metadata().Bucket(k))
		}
		require.NotNil(t, tx.Metadata().Bucket(cfIndexParentBucketKey))
		return nil
	}))
	require.NoError(t, DropTxIndex(db, nil))
	require.NoError(t, DropCfIndex(db, nil))
	initIndexesAtTip(t, db, &chainhash.Hash{}, -1, tx, addr, cf)
}

func TestDropIndexWithoutTip(t *testing.T) {
	for _, kind := range []string{"tx", "filter", "address"} {
		for _, missing := range []string{"tip", "tips bucket", "primary and tip"} {
			if missing == "primary and tip" && kind != "tx" {
				continue
			}
			t.Run(kind+"/"+missing, func(t *testing.T) {
				db, idx, roots := dropFixture(t, kind)
				require.NoError(t, db.Update(func(tx database.Tx) error {
					meta := tx.Metadata()
					if missing == "tips bucket" {
						return meta.DeleteBucket(indexTipsBucketName)
					}
					if missing == "primary and tip" {
						if err := meta.DeleteBucket(idx.Key()); err != nil {
							return err
						}
					}
					return meta.Bucket(indexTipsBucketName).Delete(idx.Key())
				}))
				require.NoError(t, dropIndex(db, idx.Key(), idx.Name(), nil))
				assertDropFinished(t, db, idx, roots)
			})
		}
	}
}

func TestResumeDropChecksAllMarkers(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	db := createIndexersTestDB(t, params)
	addr, cf := NewAddrIndex(db, params), NewCfIndex(db, params)
	tip := &chainhash.Hash{12}
	initIndexesAtTip(t, db, tip, 3, addr, cf)
	mark := func(value []byte) {
		t.Helper()
		require.NoError(t, db.Update(func(tx database.Tx) error {
			tips := tx.Metadata().Bucket(indexTipsBucketName)
			if err := tips.Put(indexDropKey(addr.Key()), addr.Key()); err != nil {
				return err
			}
			return tips.Put(indexDropKey(cf.Key()), value)
		}))
	}
	mark(addr.Key())
	tracked := &dropDB{DB: db}
	m := NewManager(tracked, []Indexer{addr, cf})
	var damaged database.Error
	require.ErrorAs(t, m.maybeFinishDrops(nil), &damaged)
	require.Equal(t, database.ErrCorruption, damaged.ErrorCode)
	require.Zero(t, tracked.writes)
	assertIndexerTip(t, db, addr, tip, 3)
	assertIndexerTip(t, db, cf, tip, 3)

	mark(cf.Key())
	require.NoError(t, m.maybeFinishDrops(nil))
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.Empty(t, InitializedIndexes(tx))
		require.False(t, CfIndexDropPending(tx))
		return nil
	}))
}

func TestDropMissingTipsRetry(t *testing.T) {
	for _, kind := range []string{"tx", "filter", "address"} {
		t.Run(kind, func(t *testing.T) {
			db, idx, roots := dropFixture(t, kind)
			require.NoError(t, db.DB.Update(func(tx database.Tx) error {
				return tx.Metadata().DeleteBucket(indexTipsBucketName)
			}))
			// Failure to publish the marker rolls back the tips bucket.
			db.badWrite = 1
			require.ErrorIs(t, dropIndex(db, idx.Key(), idx.Name(), nil), db.fault)
			require.NoError(t, db.DB.View(func(tx database.Tx) error {
				require.Nil(t, tx.Metadata().Bucket(indexTipsBucketName))
				return nil
			}))

			// Once the marker commits, startup can finish the interrupted
			// operation even though no index height was available.
			db.badWrite = db.writes + 2
			require.ErrorIs(t, dropIndex(db, idx.Key(), idx.Name(), nil), db.fault)
			require.NoError(t, db.DB.View(func(tx database.Tx) error {
				tips := tx.Metadata().Bucket(indexTipsBucketName)
				require.Nil(t, tips.Get(idx.Key()))
				require.Equal(t, idx.Key(), tips.Get(indexDropKey(idx.Key())))
				for _, root := range roots {
					require.Equal(t, []byte{1}, tx.Metadata().Bucket(root).Get([]byte("row")))
				}
				return nil
			}))
			require.NoError(t, NewManager(db.DB, []Indexer{idx}).maybeFinishDrops(nil))
			assertDropFinished(t, db.DB, idx, roots)
		})
	}
}

func TestDropIndexesSelection(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	db := &dropDB{DB: createIndexersTestDB(t, params), fault: errors.New("cannot read maintenance state")}
	addr, tx, cf := NewAddrIndex(db.DB, params), NewTxIndex(db.DB), NewCfIndex(db.DB, params)
	tip := &chainhash.Hash{33}
	initIndexesAtTip(t, db.DB, tip, 4, tx, addr, cf)
	require.NoError(t, DropIndexes(db, IndexState{}, nil))
	stop := make(chan struct{})
	close(stop)
	require.ErrorIs(t, DropTxIndex(db, stop), blockchain.ErrInterruptRequested)
	require.Zero(t, db.views)
	db.badView = 1
	require.ErrorIs(t, DropTxIndex(db, nil), db.fault)
	require.Zero(t, db.writes)

	// A pending filter repair is independent of removing transactions.
	// An I/O error while starting the address drop must leave both tips.
	require.NoError(t, db.DB.Update(func(tx database.Tx) error {
		return tx.Metadata().Bucket(indexTipsBucketName).Put(indexDropKey(cf.Key()), addr.Key())
	}))
	db.badWrite = 1
	require.ErrorIs(t, DropTxIndex(db, nil), db.fault)
	assertIndexerTip(t, db.DB, addr, tip, 4)
	assertIndexerTip(t, db.DB, tx, tip, 4)
	require.NoError(t, DropTxIndex(db, nil))
	assertIndexerTip(t, db.DB, cf, tip, 4)
	require.NoError(t, db.DB.View(func(tx database.Tx) error {
		require.Equal(t, IndexState{CfIndex: true}, InitializedIndexes(tx))
		require.True(t, CfIndexDropPending(tx))
		return nil
	}))
}
