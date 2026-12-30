// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package expiryindex

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/stretchr/testify/require"
)

// Index-level fixtures only. Feed malformed inputs at the manager
// boundary. A failed operation must not change any committed record.
func TestSharedTransitionErrors(t *testing.T) {
	p := &chaincfg.ObtcRegTestParams
	db, err := sharedutxo.Open(filepath.Join(t.TempDir(), "index"), p)
	require.NoError(t, err)
	defer db.Close()
	idx, err := NewExpiryIndex(db, p)
	require.NoError(t, err)
	m := &SharedManager{idx}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		if _, err := tx.Metadata().CreateBucket(bktExpiryMeta); err != nil {
			return err
		}
		initial := sharedState{hash: *p.GenesisHash, root: NewMuHash(), pages: NewMuHash()}
		return initial.save(tx)
	}))
	first, _, original := buildSafetyBlock(t, 1, *p.GenesisHash, true)
	spec := safetyTxSpec{prevOut: original[0], stxoHeight: 1, stxoAmount: 50_0000_0000, outputAmounts: []int64{800, 700, 400}, addMarker: true}
	second, journal, _ := buildSafetyBlock(t, 2, *first.Hash(), false, spec)
	require.NoError(t, db.Update(func(tx database.Tx) error { return m.ConnectBlock(tx, first, nil) }))
	type snapshot struct {
		Height        int32
		Hash          chainhash.Hash
		Checksum      [32]byte
		Rows          []sharedutxo.Coin
		First, Second bool
	}
	capture := func() snapshot {
		t.Helper()
		var out snapshot
		require.NoError(t, db.View(func(tx database.Tx) error {
			s, err := loadSharedState(tx)
			if err != nil {
				return err
			}
			out.Height = s.height
			out.Hash = s.hash
			out.Checksum = s.checksum(tx, false)
			out.First, err = sharedutxo.HasGuard(tx, *first.Hash())
			if err != nil {
				return err
			}
			out.Second, err = sharedutxo.HasGuard(tx, *second.Hash())
			if err != nil {
				return err
			}
			got := NewMuHash()
			counts, err := sharedutxo.Audit(tx, s.height, got, func(c sharedutxo.Coin) error {
				c.Script = append([]byte(nil), c.Script...)
				out.Rows = append(out.Rows, c)
				return nil
			}, func() bool { return false })
			if err != nil {
				return err
			}
			require.Equal(t, s.pages.Digest(), got.Digest())
			require.EqualValues(t, s.stats.totalUTXOs, counts.Outputs)
			require.EqualValues(t, s.stats.totalExpiryKeys, counts.Heights)
			return nil
		}))
		return out
	}
	before := capture()
	check := func(t *testing.T, want snapshot, op func(database.Tx) error) {
		t.Helper()
		err := db.Update(op)
		require.Error(t, err)
		var rule blockchain.RuleError
		require.False(t, errors.As(err, &rule))
		require.Equal(t, want, capture())
	}
	for _, caseName := range []string{"wrong-parent", "zero-height", "journal-old", "journal-new", "journal-value", "journal-flag", "journal-script", "bad-output", "double-spend", "missing-input", "stale-guard", "missing-checksum", "no-guard-table", "invalid-counters", "wrong-net", "not-active"} {
		t.Run("attach-"+caseName, func(t *testing.T) {
			check(t, before, func(tx database.Tx) error {
				b := second
				j := append([]blockchain.SpentTxOut(nil), journal...)
				switch caseName {
				case "wrong-parent":
					b, _, _ = buildSafetyBlock(t, 2, chainhash.Hash{}, false, spec)
				case "zero-height":
					b, _, _ = buildSafetyBlock(t, 0, *first.Hash(), false, spec)
				case "journal-old":
					j[0].Height = 0
				case "journal-new":
					j[0].Height = 3
				case "journal-value":
					j[0].Amount--
				case "journal-flag":
					j[0].IsCoinBase = false
				case "journal-script":
					j[0].PkScript = []byte{0x52}
				case "bad-output":
					wrong := spec
					wrong.outputAmounts = []int64{1, -1}
					b, j, _ = buildSafetyBlock(t, 2, *first.Hash(), false, wrong)
				case "double-spend":
					b, j, _ = buildSafetyBlock(t, 2, *first.Hash(), false, spec, spec)
				case "missing-input":
					wrong := spec
					wrong.prevOut.Index++
					b, _, _ = buildSafetyBlock(t, 2, *first.Hash(), false, wrong)
					return idx.applyShared(tx, b, nil, false, true)
				case "stale-guard":
					require.NoError(t, sharedutxo.SaveGuard(tx, *b.Hash(), [32]byte{}, [32]byte{}))
				case "no-guard-table":
					require.NoError(t, tx.Metadata().DeleteBucket([]byte("shared-undo-guards-v1")))
				case "missing-checksum":
					require.NoError(t, tx.Metadata().Bucket(bktExpiryMeta).Delete(keySharedSeal))
				case "invalid-counters":
					s, err := loadSharedState(tx)
					require.NoError(t, err)
					s.stats.totalUTXOs = sharedutxo.MaxLiveOutputs + 1
					return s.save(tx)
				case "wrong-net":
					other := *idx
					other.params = &chaincfg.ObtcTestNetParams
					return other.applyShared(tx, b, j, false, false)
				case "not-active":
					other := *idx
					other.disabled = true
					return other.applyShared(tx, b, j, false, false)
				}
				return m.ConnectBlock(tx, b, j)
			})
		})
	}
	require.NoError(t, db.Update(func(tx database.Tx) error { return m.ConnectBlock(tx, second, journal) }))
	after := capture()
	require.Len(t, after.Rows, 3)
	require.True(t, after.First && after.Second)
	for _, caseName := range []string{"wrong-height", "bad-restored-coin", "missing-created-output", "removed-guard", "corrupt-undo-guard", "missing-pages"} {
		t.Run("detach-"+caseName, func(t *testing.T) {
			check(t, after, func(tx database.Tx) error {
				j := append([]blockchain.SpentTxOut(nil), journal...)
				guard := tx.Metadata().Bucket([]byte("shared-undo-guards-v1"))
				switch caseName {
				case "wrong-height":
					j[0].Height = 4
				case "bad-restored-coin":
					j[0].Amount = -1
				case "missing-created-output":
					batch := sharedutxo.NewBatch(tx)
					_, err := batch.Spend(after.Rows[1].Point, nil)
					require.NoError(t, err)
					_, err = batch.Apply(NewMuHash())
					require.NoError(t, err)
				case "removed-guard":
					require.NoError(t, guard.Delete(second.Hash()[:]))
				case "corrupt-undo-guard":
					require.NoError(t, guard.Put(second.Hash()[:], make([]byte, 64)))
				case "missing-pages":
					require.NoError(t, tx.Metadata().Bucket(bktExpiryMeta).Delete(keySharedPages))
				}
				return m.DisconnectBlock(tx, second, j)
			})
		})
	}
	require.NoError(t, db.Update(func(tx database.Tx) error { return m.DisconnectBlock(tx, second, journal) }))
	recovered := capture()
	require.Equal(t, before.Height, recovered.Height)
	require.Equal(t, before.Hash, recovered.Hash)
	require.Equal(t, before.Rows, recovered.Rows)
	require.True(t, recovered.First && !recovered.Second)
	require.NoError(t, db.Update(func(tx database.Tx) error { return m.ConnectBlock(tx, second, journal) }))
	require.Equal(t, after.Rows, capture().Rows)
}
