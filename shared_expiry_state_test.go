// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Feed exactly the same pre-REAP blocks to each store. A disputed input
// may be unknown, known but not eligible or from another height. All
// valid local stores must return the same canonical prefix to consensus.
func TestSharedREAPDispute(t *testing.T) {
	var blocks []*btcutil.Block
	var ref sharedResult
	var all [][]blockchain.ReapPrefixCandidate
	exercise := func(s *server) [][]blockchain.ReapPrefixCandidate {
		start := sharedRead(t, s)
		best := s.chain.BestSnapshot()
		rows, err := s.expiryIndex.ReapPrefixCandidates(best.Height+1, 1000)
		require.NoError(t, err)
		require.NotEmpty(t, rows)
		valid := rows[0].OutPoint
		wrong := wire.OutPoint{Index: math.MaxUint32}
		known := start.Coins[len(start.Coins)-1].OutPoint
		if known == valid {
			known = start.Coins[0].OutPoint
		}
		require.NotEqual(t, valid, known)
		var got [][]blockchain.ReapPrefixCandidate
		for _, ops := range [][]wire.OutPoint{{valid}, {wrong}, {known}, {valid, wrong}, {wrong, valid}, {valid, valid}} {
			var inputs []*wire.TxIn
			for _, op := range ops {
				inputs = append(inputs, &wire.TxIn{PreviousOutPoint: op})
			}
			prefix, err := s.expiryIndex.ReapPrefixForBlock(best.Hash, best.Height+1, inputs)
			require.NoError(t, err)
			require.Equal(t, rows[:min(len(rows), len(inputs))], prefix)
			got = append(got, prefix)
		}
		_, err = s.expiryIndex.ReapPrefixForBlock(chainhash.Hash{}, best.Height+1, nil)
		require.Error(t, err)
		_, err = s.expiryIndex.ReapPrefixForBlock(best.Hash, best.Height+2, nil)
		require.Error(t, err)
		if sharedutxo.Managed(s.db) {
			// Make a single local lookup page unreadable in a throwaway writer.
			// The dispute lookup should propagate a storage error.
			abort := errors.New("rolled back")
			require.ErrorIs(t, s.db.Update(func(tx database.Tx) error {
				v, err := s.expiryIndex.NewReorgView(tx, best.Hash, best.Height)
				require.NoError(t, err)
				routes := tx.Metadata().Bucket([]byte("shared-heights-by-tx-prefix-v1"))
				key := binary.BigEndian.AppendUint32(nil, binary.BigEndian.Uint32(known.Hash[:4])>>12)
				old := bytes.Clone(routes.Get(key))
				require.NotEmpty(t, old)
				old[len(old)-1] ^= 1
				require.NoError(t, routes.Put(key, old))
				validator, ok := v.(interface {
					ReapPrefixForBlock(chainhash.Hash, int32, []*wire.TxIn) ([]blockchain.ReapPrefixCandidate, error)
				})
				require.True(t, ok)
				_, err = validator.ReapPrefixForBlock(best.Hash, best.Height+1, []*wire.TxIn{{PreviousOutPoint: known}})
				require.ErrorContains(t, err, "checksum mismatch")
				return abort
			}), abort)
		}
		require.Equal(t, start, sharedRead(t, s))
		return got
	}
	withRestartNode(t, sharedArgs(t, false), func(s *server) {
		mineSharedTestBlocks(t, s, 144)
		for i := int32(1); i <= 144; i++ {
			b, err := s.chain.BlockByHeight(i)
			require.NoError(t, err)
			blocks = append(blocks, b)
		}
		ref = sharedRead(t, s)
		all = exercise(s)
	})
	args := sharedArgs(t, true)
	withRestartNode(t, args, func(s *server) {
		for _, b := range blocks {
			main, orphan, err := s.chain.ProcessBlock(btcutil.NewBlock(b.MsgBlock().Copy()), blockchain.BFNone)
			require.NoError(t, err)
			require.True(t, main)
			require.False(t, orphan)
		}
		require.Equal(t, ref, sharedRead(t, s))
		require.Equal(t, all, exercise(s))
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, ref, sharedRead(t, s))
		generateRestartBlocks(t, s, 1)
		require.EqualValues(t, 145, sharedRead(t, s).Snapshot.TipHeight)
	})
}

func TestSharedRejectCorruptStore(t *testing.T) {
	for _, name := range []string{"checksum-byte", "checksum-missing", "pages-empty", "pages-missing", "hash-size", "utxo-missing", "guard-table", "directory", "route", "rebuild", "state-key"} {
		t.Run(name, func(t *testing.T) {
			var dst string
			var ref sharedResult
			args := sharedArgs(t, true)
			withRestartNode(t, args, func(s *server) {
				generateRestartBlocks(t, s, 4)
				dst = blockDbPath(cfg.DbType)
				ref = sharedRead(t, s)
			})
			p := &chaincfg.ObtcRegTestParams
			db, err := sharedutxo.Open(dst, p)
			require.NoError(t, err)
			var restore func(database.Tx) error
			require.NoError(t, db.Update(func(tx database.Tx) error {
				meta := tx.Metadata()
				idx := meta.Bucket([]byte("expiry-meta"))
				var key string
				switch name {
				case "checksum-byte", "checksum-missing":
					key = "shared-state-checksum-v1"
				case "pages-empty", "pages-missing":
					key = "shared-page-state-v1"
				case "hash-size":
					key = "accumulator-tip-hash"
				case "rebuild":
					key = "rebuild-writer"
				case "state-key":
					k := []byte("utxostateconsistency")
					old := bytes.Clone(meta.Get(k))
					require.NotEmpty(t, old)
					restore = func(tx database.Tx) error { return tx.Metadata().Put(k, old) }
					return meta.Put(k, make([]byte, 32))
				default:
					bucket := map[string]string{"utxo-missing": "utxosetv2", "guard-table": "shared-undo-guards-v1", "directory": "shared-coins-by-height-v1", "route": "shared-heights-by-tx-prefix-v1"}[name]
					require.NotEmpty(t, bucket)
					var entries []struct{ k, v []byte }
					err := meta.Bucket([]byte(bucket)).ForEach(func(k, v []byte) error {
						entries = append(entries, struct{ k, v []byte }{bytes.Clone(k), bytes.Clone(v)})
						return nil
					})
					require.NoError(t, err)
					restore = func(tx database.Tx) error {
						b, err := tx.Metadata().CreateBucket([]byte(bucket))
						if err != nil {
							return err
						}
						for _, entry := range entries {
							if err := b.Put(entry.k, entry.v); err != nil {
								return err
							}
						}
						return nil
					}
					return meta.DeleteBucket([]byte(bucket))
				}
				k := []byte(key)
				old := bytes.Clone(idx.Get(k))
				restore = func(tx database.Tx) error {
					b := tx.Metadata().Bucket([]byte("expiry-meta"))
					if old == nil {
						return b.Delete(k)
					}
					return b.Put(k, old)
				}
				if name == "rebuild" {
					return idx.Put(k, []byte{1})
				}
				require.NotEmpty(t, old)
				switch name {
				case "checksum-byte":
					value := bytes.Clone(old)
					value[0] ^= 1
					return idx.Put(k, value)
				case "pages-empty", "hash-size":
					return idx.Put(k, []byte{0})
				default:
					return idx.Delete(k)
				}
			}))
			require.NoError(t, db.Close())
			db, err = sharedutxo.Open(dst, p)
			if err == nil {
				_, err = newSharedChain(db, new(sharedFailure))
				require.NoError(t, db.Close())
			}
			require.Error(t, err, "unexpected successful reopen for %s", name)
			if name == "checksum-byte" || name == "checksum-missing" {
				require.ErrorContains(t, err, "shared metadata checksum mismatch")
			}
			// This repair is only for the test fixture. Restore its exact bytes,
			// then require every logical field to match after a cold open.
			raw, err := database.Open("ffldb", dst, p.Net)
			require.NoError(t, err)
			require.NoError(t, raw.Update(restore))
			require.NoError(t, raw.Close())
			withRestartNode(t, args, func(s *server) { require.Equal(t, ref, sharedRead(t, s)) })
		})
	}
}
