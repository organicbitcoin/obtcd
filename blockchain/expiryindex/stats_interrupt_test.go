// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

type statsStopTx struct {
	database.Tx
	target []byte
	stop   chan struct{}
}

func (tx statsStopTx) Metadata() database.Bucket {
	return statsStopRoot{tx.Tx.Metadata(), tx.target, tx.stop}
}

type statsRootBucket interface{ database.Bucket }

type statsStopRoot struct {
	statsRootBucket
	target []byte
	stop   chan struct{}
}

func (root statsStopRoot) Bucket(name []byte) database.Bucket {
	b := root.statsRootBucket.Bucket(name)
	if bytes.Equal(name, root.target) {
		return statsStopBucket{b, root.stop}
	}
	return b
}

type statsStopBucket struct {
	statsRootBucket
	stop chan struct{}
}

func (b statsStopBucket) Cursor() database.Cursor {
	close(b.stop)
	return b.statsRootBucket.Cursor()
}

func (b statsStopBucket) Put(key, value []byte) error {
	err := b.statsRootBucket.Put(key, value)
	if bytes.Equal(key, keyStatsTotalExpiryKeys) {
		close(b.stop)
	}
	return err
}

func TestLegacyStatsMigrationInterrupt(t *testing.T) {
	for _, target := range [][]byte{nil, bktOutpoint2Expiry, bktExpiry2Outpoints,
		bktReapStrictCandidates, bktOutpoint2ReapStrict, bktExpiryMeta} {
		t.Run(string(target), func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			before, err := idx.GetStats()
			require.NoError(t, err)
			require.NoError(t, db.Update(removePersistedStats))
			stop := make(chan struct{})
			if target == nil {
				close(stop)
			}
			idx.SetInterrupt(stop)
			err = db.Update(func(tx database.Tx) error {
				return idx.Create(statsStopTx{tx, target, stop})
			})
			require.ErrorIs(t, err, errRebuildInterrupted)
			require.NoError(t, db.View(func(tx database.Tx) error {
				_, found, err := dbGetIndexStats(tx)
				require.False(t, found)
				return err
			}))
			require.ErrorIs(t, idx.Init(), errRebuildInterrupted)
			idx.SetInterrupt(nil)
			require.NoError(t, idx.Init())
			after, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}
