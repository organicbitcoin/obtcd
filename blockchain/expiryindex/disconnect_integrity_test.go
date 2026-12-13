// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestDisconnectBlockChecksCreatedOutputs(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
	}{
		{"missing", "missing expiry mapping"},
		{"wrong-height", "unexpected expiry key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, idx, cleanup := setupSafetyIndex(t)
			defer cleanup()

			// Reverse traversal removes the second transaction before it
			// reaches the damaged coinbase. All those writes must roll back.
			block, spent, created := buildSafetyBlock(t, 12, chainhash.Hash{}, true, safetyTxSpec{
				prevOut: makeOutPoint(1, 0), outputAmounts: []int64{100, 200},
			})
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := idx.ConnectBlock(tx, block, spent); err != nil {
					return err
				}
				// Keep the four mappings and counts mutually consistent,
				// changing only the coinbase relative to the block and root.
				if tc.name == "missing" {
					return idx.disconnectTxOut(tx, &created[0])
				}
				return idx.connectTxOut(tx, &created[0], block.Height()-1,
					block.MsgBlock().Transactions[0].TxOut[0].Value)
			}))
			before, err := idx.GetAccumulatorSnapshot()
			require.NoError(t, err)
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			rows := scanSafetyRows(t, idx)

			err = db.Update(func(tx database.Tx) error {
				return idx.DisconnectBlock(tx, block, spent)
			})
			require.ErrorContains(t, err, tc.reason)
			after, err := idx.GetAccumulatorSnapshot()
			require.NoError(t, err)
			require.Equal(t, before, after)
			require.Equal(t, block.Height(), idx.curTipHeight)
			afterStats, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, stats, afterStats)
			require.Equal(t, rows, scanSafetyRows(t, idx))
		})
	}
}

func TestDisconnectBlockBIP30MissingOutput(t *testing.T) {
	for _, pair := range []struct{ original, repeat int32 }{{91722, 91880}, {91812, 91842}} {
		t.Run(fmt.Sprint(pair.original), func(t *testing.T) {
			db, idx := newBIP30TestIndex(t)
			original := bip30Fixture(t, pair.original)
			repeat := bip30Fixture(t, pair.repeat)
			op := wire.OutPoint{Hash: *original.Transactions()[0].Hash()}
			disconnect := func(block *btcutil.Block) error {
				return db.Update(func(tx database.Tx) error {
					return idx.DisconnectBlock(tx, block, nil)
				})
			}
			for _, block := range []*btcutil.Block{original, repeat} {
				require.NoError(t, db.Update(func(tx database.Tx) error {
					return idx.ConnectBlock(tx, block, nil)
				}))
			}
			// The repeat itself is never exempt. Its stage change must
			// roll back together with a failed disconnect.
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return idx.disconnectTxOut(tx, &op)
			}))
			stage := readBIP30Meta(t, db, keyBIP30Checked)
			before, err := idx.GetAccumulatorSnapshot()
			require.NoError(t, err)
			require.ErrorContains(t, disconnect(repeat), "missing expiry mapping")
			require.Equal(t, stage, readBIP30Meta(t, db, keyBIP30Checked))
			after, err := idx.GetAccumulatorSnapshot()
			require.NoError(t, err)
			require.Equal(t, before, after)

			require.NoError(t, db.Update(func(tx database.Tx) error {
				return idx.connectTxOut(tx, &op, pair.repeat, repeat.MsgBlock().Transactions[0].TxOut[0].Value)
			}))
			require.NoError(t, disconnect(repeat))

			// The identical coinbase on a different fork is not exempt.
			msg := *original.MsgBlock()
			msg.Header.Nonce++
			fork := btcutil.NewBlock(&msg)
			fork.SetHeight(pair.original)
			require.ErrorContains(t, disconnect(fork), "missing expiry mapping")

			other, _, _ := buildSafetyBlock(t, pair.original, chainhash.Hash{}, true)
			msg = *original.MsgBlock()
			msg.Transactions = other.MsgBlock().Transactions
			other = btcutil.NewBlock(&msg)
			other.SetHeight(pair.original)
			require.ErrorContains(t, disconnect(other), "missing expiry mapping")

			original.SetHeight(pair.original + 1)
			require.ErrorContains(t, disconnect(original), "missing expiry mapping")
			original.SetHeight(pair.original)
			idx.params = &chaincfg.ObtcRegTestParams
			require.ErrorContains(t, disconnect(original), "missing expiry mapping")
			idx.params = &chaincfg.ObtcMainNetParams

			// A deeper rollback reaches the overwritten original with no
			// undo record for it. Do not remove anything a second time.
			require.NoError(t, disconnect(original))
			empty, err := idx.GetAccumulatorSnapshot()
			require.NoError(t, err)
			require.Equal(t, NewMuHash().Digest(), empty.Root)
			require.Equal(t, pair.original-1, empty.TipHeight)
			require.Empty(t, scanSafetyRows(t, idx))
		})
	}
}
