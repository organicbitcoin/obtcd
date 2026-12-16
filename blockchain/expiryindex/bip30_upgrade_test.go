// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Reproduce old databases built entirely by replay, entirely by a UTXO scan,
// or by a mix of the two. The marker is deliberately absent in each fixture.
// Construct the extra elements from the original blocks, not the repair table.
func legacyBIP30Index(t *testing.T, height int32, stale []int32) (database.DB, AccumulatorSnapshot) {
	t.Helper()
	db, idx := newBIP30TestIndex(t)
	for _, h := range []int32{91722, 91812, 91842, 91880} {
		if h > height {
			break
		}
		b := bip30Fixture(t, h)
		require.NoError(t, db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, b, nil) }))
	}
	clean, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	clean.TipHeight = height
	var extra [][]byte
	for _, h := range stale {
		op := wire.OutPoint{Hash: *bip30Fixture(t, h).Transactions()[0].Hash()}
		extra = append(extra, computeEntryData(&op, uint64(h)+362880))
	}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		if err := tx.Metadata().Bucket(bktExpiryMeta).Delete(keyBIP30Checked); err != nil {
			return err
		}
		mh, err := dbGetAccumulatorState(tx)
		if err != nil {
			return err
		}
		for _, data := range extra {
			mh.Add(data)
		}
		if err := dbPutAccumulatorState(tx, mh); err != nil {
			return err
		}
		return dbPutTipHeightIndexed(tx, height)
	}))
	return db, clean
}

func readBIP30Meta(t *testing.T, db database.DB, key []byte) []byte {
	t.Helper()
	var result []byte
	require.NoError(t, db.View(func(tx database.Tx) error {
		v, err := dbGetIndexMeta(tx, key)
		result = bytes.Clone(v)
		return err
	}))
	return result
}

func TestBIP30LegacyUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name   string
		height int32
		stale  []int32
	}{
		{"between-originals", 91722, nil},
		{"before-overwrites", 91812, nil},
		{"first-only", 91842, []int32{91812}},
		{"first-already-correct", 91842, nil},
		{"replayed-both", 91880, []int32{91812, 91722}},
		{"rebuilt-between-overwrites", 91880, []int32{91722}},
		{"only-first-residue", 91880, []int32{91812}},
		{"clean-snapshot", 91880, nil},
		{"last-precommitment-tip", chaincfg.ObtcMainNetActivationHeight - 1, []int32{91722, 91812}},
		{"already-consistent-after-activation", chaincfg.ObtcMainNetActivationHeight, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, clean := legacyBIP30Index(t, tc.height, tc.stale)
			old := readBIP30Meta(t, db, keyAccumulatorState)
			idx, err := NewExpiryIndex(db, &chaincfg.ObtcMainNetParams)
			require.NoError(t, err)
			before := scanSafetyRows(t, idx)
			// The generic manager may create a missing index tip even when
			// the expiry buckets and their own version already exist.
			require.NoError(t, db.Update(idx.Create))
			require.Nil(t, readBIP30Meta(t, db, keyBIP30Checked))
			require.NoError(t, idx.Init())
			got, err := idx.GetAccumulatorSnapshot()
			require.NoError(t, err)
			require.Equal(t, clean, got)
			require.Equal(t, before, scanSafetyRows(t, idx))
			_, err = idx.AuditStats()
			require.NoError(t, err)
			marker := []byte{0}
			switch {
			case tc.height >= 91880:
				marker = []byte{2}
			case tc.height >= 91842:
				marker = []byte{1}
			}
			require.Equal(t, marker, readBIP30Meta(t, db, keyBIP30Checked))
			stored := readBIP30Meta(t, db, keyAccumulatorState)
			if len(tc.stale) == 0 {
				require.Equal(t, old, stored)
			} else {
				require.NotEqual(t, old, stored)
			}
			// An interrupt would stop a second full scan. An already checked
			// database must be ready without touching any accumulator rows.
			stop := make(chan struct{})
			close(stop)
			reopened, err := NewExpiryIndex(db, &chaincfg.ObtcMainNetParams)
			require.NoError(t, err)
			reopened.SetInterrupt(stop)
			require.NoError(t, reopened.Init())
			require.Equal(t, stored, readBIP30Meta(t, db, keyAccumulatorState))
		})
	}
}

func TestBIP30UpgradeFailsAtomically(t *testing.T) {
	for _, tc := range []struct {
		name   string
		height int32
		stale  []int32
		reason string
	}{
		{"before-first-overwrite", 91841, []int32{91812}, "not explained"},
		{"not-yet-overwritten", 91842, []int32{91722}, "not explained"},
		{"extra-copy", 91880, []int32{91722, 91722}, "not explained"},
		{"activation", chaincfg.ObtcMainNetActivationHeight, []int32{91812}, "after activation"},
		{"chain-ahead", 91880, []int32{91722}, "after activation"},
		{"stop", 91880, []int32{91722}, "interrupted"},
		{"commit-error", 91880, []int32{91722}, "failed to mark"},
		{"invalid-key", 91880, nil, "outpoint"},
		{"invalid-expiry", 91880, nil, "expiry key"},
		{"wrong-count", 91880, nil, "scanned"},
		{"invalid-state", 91880, nil, "invalid serialized"},
		{"invalid-marker", 91880, nil, "invalid expiry BIP30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, clean := legacyBIP30Index(t, tc.height, tc.stale)
			idx, err := NewExpiryIndex(db, &chaincfg.ObtcMainNetParams)
			require.NoError(t, err)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				bucket := tx.Metadata().Bucket(bktOutpoint2Expiry)
				switch tc.name {
				case "invalid-key":
					return bucket.Put([]byte{1}, encodeExpiryKey(100))
				case "invalid-expiry":
					return bucket.Put(encodeOutPoint(&wire.OutPoint{}), []byte{1})
				case "invalid-state":
					return dbPutIndexMeta(tx, keyAccumulatorState, make([]byte, muhashSerializedSize))
				case "invalid-marker":
					return dbPutIndexMeta(tx, keyBIP30Checked, []byte{3})
				case "wrong-count":
					return dbPutIndexStats(tx, persistedIndexStats{totalUTXOs: 4, totalExpiryKeys: 2})
				}
				return nil
			}))
			switch tc.name {
			case "chain-ahead":
				idx.SetChainAccessor(&safetyMockChain{bestHeight: chaincfg.ObtcMainNetActivationHeight})
			case "stop":
				stop := make(chan struct{})
				close(stop)
				idx.SetInterrupt(stop)
			case "commit-error":
				idx.db = reindexInterceptDB{DB: db, wrapMetadata: func(meta database.Bucket) database.Bucket {
					return newReindexInterceptBucket(meta, nil, map[string]error{string(keyBIP30Checked): errors.New("failed to mark")}, nil)
				}}
			}
			before := readBIP30Meta(t, db, keyAccumulatorState)
			marker := readBIP30Meta(t, db, keyBIP30Checked)
			err = idx.Init()
			require.ErrorContains(t, err, tc.reason)
			require.Equal(t, before, readBIP30Meta(t, db, keyAccumulatorState))
			require.Equal(t, marker, readBIP30Meta(t, db, keyBIP30Checked))
			if tc.name == "stop" || tc.name == "commit-error" {
				retry, err := NewExpiryIndex(db, &chaincfg.ObtcMainNetParams)
				require.NoError(t, err)
				require.NoError(t, retry.Init())
				got, err := retry.GetAccumulatorSnapshot()
				require.NoError(t, err)
				require.Equal(t, clean, got)
			}
		})
	}
}

func TestBIP30MuHashRejectsInvalidElements(t *testing.T) {
	mh := NewMuHash()
	mh.Add([]byte("previous state"))
	original := mh.Serialize()
	for _, offset := range []int{0, muhashByteLen} {
		for _, bad := range [][]byte{make([]byte, muhashByteLen), bigIntToLE(muhashPrime, muhashByteLen), bytes.Repeat([]byte{255}, muhashByteLen)} {
			t.Run(fmt.Sprintf("offset-%d-byte-%d", offset, bad[0]), func(t *testing.T) {
				raw := bytes.Clone(original)
				copy(raw[offset:], bad)
				require.Error(t, mh.Deserialize(raw))
				require.Equal(t, original, mh.Serialize())
			})
		}
	}
}

func TestBIP30UpgradeFromPartiallyCheckedHistory(t *testing.T) {
	// An older build indexed the second repeat after the first was audited.
	db, clean := legacyBIP30Index(t, 91880, []int32{91722})
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return dbPutIndexMeta(tx, keyBIP30Checked, []byte{1})
	}))
	idx, err := NewExpiryIndex(db, &chaincfg.ObtcMainNetParams)
	require.NoError(t, err)
	require.NoError(t, idx.Init())
	snapshot, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, clean, snapshot)
	require.Equal(t, []byte{2}, readBIP30Meta(t, db, keyBIP30Checked))
}

func TestBIP30LegacySchemaAtActivation(t *testing.T) {
	for _, h := range []int32{91880, chaincfg.ObtcMainNetActivationHeight} {
		t.Run(fmt.Sprint(h), func(t *testing.T) {
			db, _ := legacyBIP30Index(t, h, []int32{91812})
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return dbPutIndexVersion(tx, CurrentIndexVersion-1)
			}))
			idx, err := NewExpiryIndex(db, &chaincfg.ObtcMainNetParams)
			require.NoError(t, err)
			if h == 91880 {
				idx.SetChainAccessor(&safetyMockChain{bestHeight: chaincfg.ObtcMainNetActivationHeight})
			}
			oldVersion := readBIP30Meta(t, db, keyIndexVersion)
			oldState := readBIP30Meta(t, db, keyAccumulatorState)
			oldRows := scanSafetyRows(t, idx)
			require.NoError(t, db.Update(idx.Create))
			require.ErrorContains(t, idx.Init(), "cannot reset")
			require.Equal(t, oldVersion, readBIP30Meta(t, db, keyIndexVersion))
			require.Equal(t, oldState, readBIP30Meta(t, db, keyAccumulatorState))
			require.Equal(t, oldRows, scanSafetyRows(t, idx))
			require.Nil(t, readBIP30Meta(t, db, keyBIP30Checked))
		})
	}
}

func TestBIP30ShadowBuildMarker(t *testing.T) {
	db, idx, blocks := BIP30LifecycleFixture(t, true)
	want, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	opts := ShadowBuildOptions{ChainTipHeight: 91880, ChainTipHash: blocks[3].Hash(), BatchSize: 1}
	stop := errors.New("stop mid-build")
	build := func(abort bool) error {
		_, err := BuildShadowIndexFromUTXO(db, &chaincfg.ObtcMainNetParams, func(visit func(ShadowUTXO) error) error {
			for _, b := range blocks[2:] {
				tx := b.Transactions()[0]
				err := visit(ShadowUTXO{
					OutPoint: wire.OutPoint{Hash: *tx.Hash()}, CreateHeight: b.Height(),
					Amount: tx.MsgTx().TxOut[0].Value, IsCoinBase: true,
				})
				if err != nil {
					return err
				}
				if abort {
					return stop
				}
			}
			return nil
		}, opts)
		return err
	}
	require.Equal(t, []byte{2}, readBIP30Meta(t, db, keyBIP30Checked))
	require.ErrorContains(t, build(true), stop.Error())
	require.Nil(t, readBIP30Meta(t, db, keyBIP30Checked))
	require.NoError(t, build(false))
	require.Equal(t, []byte{2}, readBIP30Meta(t, db, keyBIP30Checked))
	got, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestBIP30UpgradeAfterBothSpends(t *testing.T) {
	// Legacy spending removes the live keys but leaves both original
	// factors. An empty set must not cause the migration to skip the audit.
	db, _ := newBIP30TestIndex(t)
	mh := NewMuHash()
	for _, h := range []int32{91722, 91812} {
		op := wire.OutPoint{Hash: *bip30Fixture(t, h).Transactions()[0].Hash()}
		mh.Add(computeEntryData(&op, uint64(h)+362880))
	}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		if err := dbPutAccumulatorState(tx, mh); err != nil {
			return err
		}
		if err := dbPutAccumulatorTipHash(tx, createTestBlock(t, 92001).Hash()); err != nil {
			return err
		}
		return dbPutTipHeightIndexed(tx, 92001)
	}))
	idx, err := NewExpiryIndex(db, &chaincfg.ObtcMainNetParams)
	require.NoError(t, err)
	require.NoError(t, idx.Init())
	got, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, NewMuHash().Digest(), got.Root)
	require.Empty(t, scanSafetyRows(t, idx))
	require.Equal(t, []byte{2}, readBIP30Meta(t, db, keyBIP30Checked))
}
