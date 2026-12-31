// Copyright (c) 2025-2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"crypto/rand"
	"fmt"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// BenchmarkOutPointEncoding benchmarks OutPoint encoding/decoding
func BenchmarkOutPointEncoding(b *testing.B) {
	// Create test outpoint
	hash, _ := chainhash.NewHashFromStr("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	outpoint := &wire.OutPoint{
		Hash:  *hash,
		Index: 12345,
	}

	b.ResetTimer()

	b.Run("Encode", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = encodeOutPoint(outpoint)
		}
	})

	encoded := encodeOutPoint(outpoint)
	b.Run("Decode", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, _ = decodeOutPoint(encoded)
		}
	})
}

// BenchmarkExpiryKeyEncoding benchmarks ExpiryKey encoding/decoding
func BenchmarkExpiryKeyEncoding(b *testing.B) {
	expiryKey := uint64(1000000)

	b.ResetTimer()

	b.Run("Encode", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = encodeExpiryKey(expiryKey)
		}
	})

	encoded := encodeExpiryKey(expiryKey)
	b.Run("Decode", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, _ = decodeExpiryKey(encoded)
		}
	})
}

// BenchmarkOrderedOutPointEncoding benchmarks ordered OutPoint encoding/decoding.
func BenchmarkOrderedOutPointEncoding(b *testing.B) {
	hash := chainhash.Hash{}
	rand.Read(hash[:])
	outpoint := &wire.OutPoint{
		Hash:  hash,
		Index: 12345,
	}

	b.ResetTimer()

	b.Run("Encode", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = encodeOrderedOutPoint(outpoint)
		}
	})

	encoded := encodeOrderedOutPoint(outpoint)
	b.Run("Decode", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, _ = decodeOrderedOutPoint(encoded)
		}
	})
}

// BenchmarkExpiryCompositeKeyEncoding benchmarks composite key encoding/decoding.
func BenchmarkExpiryCompositeKeyEncoding(b *testing.B) {
	hash := chainhash.Hash{}
	rand.Read(hash[:])
	outpoint := &wire.OutPoint{
		Hash:  hash,
		Index: 12345,
	}
	expiryKey := uint64(1000000)

	b.ResetTimer()

	b.Run("Encode", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = encodeExpiryOutpointCompositeKey(expiryKey, outpoint)
		}
	})

	encoded := encodeExpiryOutpointCompositeKey(expiryKey, outpoint)
	b.Run("Decode", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, _, _ = decodeExpiryOutpointCompositeKey(encoded)
		}
	})
}

// newBenchIndex starts with an empty parent at height 149. Keep the
// regtest activation settings so the blocks exercise commitment checks.
func newBenchIndex(t testing.TB, blocks, txCount int) *ExpiryIndex {
	t.Helper()
	db, idx, cleanup := newStatsTestIndex(t)
	t.Cleanup(cleanup)
	if err := idx.Init(); err != nil {
		t.Fatalf("initialize benchmark index: %v", err)
	}
	seedSafetyTip(t, db, idx, 149, chainhash.DoubleHashH([]byte("bench-parent")))
	for i := 0; i < blocks; i++ {
		block, spent := createBenchBlock(t, idx, txCount)
		if err := db.Update(func(tx database.Tx) error {
			return idx.ConnectBlock(tx, block, spent)
		}); err != nil {
			t.Fatalf("seed block %d: %v", block.Height(), err)
		}
	}
	return idx
}

// Each regular transaction spends a distinct pre-index output and adds
// two spendable outputs. Record the spent coins for the untimed rollback.
func createBenchBlock(t testing.TB, idx *ExpiryIndex, txCount int) (*btcutil.Block, []blockchain.SpentTxOut) {
	t.Helper()
	parent, err := idx.GetAccumulatorSnapshot()
	if err != nil {
		t.Fatalf("read benchmark parent: %v", err)
	}
	height := parent.TipHeight + 1
	coinbase := wire.NewMsgTx(1)
	coinbase.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex},
		[]byte(fmt.Sprintf("bench-%d", height)), nil))
	coinbase.AddTxOut(wire.NewTxOut(50_0000_0000, []byte{txscript.OP_TRUE}))
	coinbase.AddTxOut(wire.NewTxOut(0, BuildExpiryCommitmentScript(parent.Root)))

	txs := []*wire.MsgTx{coinbase}
	spent := make([]blockchain.SpentTxOut, 0, txCount-1)
	label := fmt.Sprintf("bench-input-%d", height)
	for i := 1; i < txCount; i++ {
		prev := statsTestOutPoint(label, uint32(i))
		tx := wire.NewMsgTx(1)
		tx.AddTxIn(wire.NewTxIn(&prev, nil, nil))
		tx.AddTxOut(wire.NewTxOut(1_000_000, []byte{txscript.OP_TRUE}))
		tx.AddTxOut(wire.NewTxOut(999_000, []byte{txscript.OP_TRUE}))
		txs = append(txs, tx)
		spent = append(spent, blockchain.SpentTxOut{
			Amount: 2_000_000, PkScript: []byte{txscript.OP_TRUE},
		})
	}
	msg := &wire.MsgBlock{
		Header: wire.BlockHeader{
			Version: 1, PrevBlock: parent.TipHash,
			Timestamp: time.Unix(int64(height), 0), Bits: 0x207fffff,
		},
		Transactions: txs,
	}
	block := btcutil.NewBlock(msg)
	block.SetHeight(height)
	msg.Header.MerkleRoot = blockchain.CalcMerkleRoot(block.Transactions(), false)
	return block, spent
}

// TestExpiryBenchmarkBlocks exercises the benchmark fixtures in normal CI.
func TestExpiryBenchmarkBlocks(t *testing.T) {
	idx := newBenchIndex(t, 2, 3)
	parent, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.EqualValues(t, 151, parent.TipHeight)
	require.True(t, idx.isCommitmentActive(parent.TipHeight))
	rows, more, err := idx.ScanExpiringUTXOs(0, 1_000_000, 100, nil)
	require.NoError(t, err)
	require.False(t, more)
	require.Len(t, rows, 10) // Two blocks with one coinbase and four regular outputs each.

	block, spent := createBenchBlock(t, idx, 3)
	for i := 0; i < 2; i++ {
		require.NoError(t, idx.CheckTemplateCommitment(block, block.Height()))
		require.NoError(t, idx.db.Update(func(tx database.Tx) error {
			return idx.ConnectBlock(tx, block, spent)
		}))
		stats, err := idx.AuditStats()
		require.NoError(t, err)
		require.Equal(t, 15, stats.TotalUTXOs)
		require.Equal(t, 3, stats.TotalExpiryKeys)
		require.NoError(t, idx.db.Update(func(tx database.Tx) error {
			return idx.DisconnectBlock(tx, block, spent)
		}))
		restored, err := idx.GetAccumulatorSnapshot()
		require.NoError(t, err)
		require.Equal(t, parent, restored)
		stats, err = idx.AuditStats()
		require.NoError(t, err)
		require.Equal(t, 10, stats.TotalUTXOs)
		require.Equal(t, 2, stats.TotalExpiryKeys)
	}
}

// Measure the database commit, restoring the parent outside the timer.
func BenchmarkConnectBlock(b *testing.B) {
	for _, txCount := range []int{1, 10, 100, 500} {
		b.Run(fmt.Sprintf("TxCount_%d", txCount), func(b *testing.B) {
			idx := newBenchIndex(b, 0, txCount)
			block, spent := createBenchBlock(b, idx, txCount)
			b.ResetTimer()
			b.ReportMetric(float64(txCount), "txs/block")
			for i := 0; i < b.N; i++ {
				if err := idx.db.Update(func(tx database.Tx) error {
					return idx.ConnectBlock(tx, block, spent)
				}); err != nil {
					b.Fatalf("connect block: %v", err)
				}
				b.StopTimer()
				if err := idx.db.Update(func(tx database.Tx) error {
					return idx.DisconnectBlock(tx, block, spent)
				}); err != nil {
					b.Fatalf("restore benchmark parent: %v", err)
				}
				b.StartTimer()
			}
		})
	}
}

func BenchmarkScanExpiringUTXOs(b *testing.B) {
	idx := newBenchIndex(b, 10, 100)
	for _, limit := range []int{10, 100, 1000, 10000} {
		b.Run(fmt.Sprintf("MaxResults_%d", limit), func(b *testing.B) {
			b.ReportMetric(float64(limit), "max_results")
			for i := 0; i < b.N; i++ {
				if _, _, err := idx.ScanExpiringUTXOs(0, 1_000_000, limit, nil); err != nil {
					b.Fatalf("scan UTXOs: %v", err)
				}
			}
		})
	}
}

func BenchmarkGetStats(b *testing.B) {
	idx := newBenchIndex(b, 5, 50)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := idx.GetStats(); err != nil {
			b.Fatalf("get stats: %v", err)
		}
	}
}

// BenchmarkGetStatsScaling compares the constant-time RPC path with the
// explicitly requested full audit as the index grows.
func BenchmarkGetStatsScaling(b *testing.B) {
	for _, total := range []int{1, 1000, 100000} {
		b.Run(fmt.Sprintf("UTXOs_%d", total), func(b *testing.B) {
			db, idx, teardown := newStatsTestIndex(b)
			defer teardown()

			const batchSize = 1000
			for start := 0; start < total; start += batchSize {
				end := start + batchSize
				if end > total {
					end = total
				}
				if err := db.Update(func(dbTx database.Tx) error {
					for i := start; i < end; i++ {
						op := wire.OutPoint{
							Hash:  chainhash.DoubleHashH([]byte(fmt.Sprintf("stats-bench-%d", i))),
							Index: uint32(i),
						}
						if err := putTxOutMappingWithoutStats(
							dbTx, &op, uint64(i%100), int64(i+1),
						); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					b.Fatalf("seed index: %v", err)
				}
			}
			distinct := total
			if distinct > 100 {
				distinct = 100
			}
			if err := db.Update(func(dbTx database.Tx) error {
				return dbPutIndexStats(dbTx, persistedIndexStats{
					totalUTXOs:      uint64(total),
					totalExpiryKeys: uint64(distinct),
				})
			}); err != nil {
				b.Fatalf("persist stats: %v", err)
			}

			b.Run("Persisted", func(b *testing.B) {
				b.ReportMetric(float64(total), "indexed_utxos")
				for i := 0; i < b.N; i++ {
					if _, err := idx.GetStats(); err != nil {
						b.Fatalf("get stats: %v", err)
					}
				}
			})
			b.Run("FullAudit", func(b *testing.B) {
				b.ReportMetric(float64(total), "indexed_utxos")
				for i := 0; i < b.N; i++ {
					if _, err := idx.AuditStats(); err != nil {
						b.Fatalf("audit stats: %v", err)
					}
				}
			})
		})
	}
}

// BenchmarkExpiryPrefixAfterDetach measures the lookup for an earlier
// height while a reorganization has removed later rows in the same view.
func BenchmarkExpiryPrefixAfterDetach(b *testing.B) {
	for _, heights := range []int{1, 144} {
		b.Run(fmt.Sprintf("heights_%d", heights), func(b *testing.B) {
			db, _, cleanup := newStatsTestIndex(b)
			defer cleanup()
			var keys [][]byte
			require.NoError(b, db.Update(func(tx database.Tx) error {
				rows := tx.Metadata().Bucket(bktExpiry2Outpoints)
				for i := 0; i < heights*20; i++ {
					op := wire.OutPoint{Index: uint32(i)}
					key := encodeExpiryOutpointCompositeKey(1000+uint64(i/20), &op)
					if err := rows.Put(key, emptyIndexValue); err != nil {
						return err
					}
					keys = append(keys, key)
				}
				return nil
			}))
			tx, err := db.Begin(true)
			require.NoError(b, err)
			defer func() { require.NoError(b, tx.Rollback()) }()
			rows := tx.Metadata().Bucket(bktExpiry2Outpoints)
			for _, key := range keys {
				require.NoError(b, rows.Delete(key))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if expiryPrefixExists(rows, 999) {
					b.Fatal("unexpected expiry height")
				}
			}
			b.StopTimer()
		})
	}
}
