// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"errors"
	"math"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func snapshotIndex(t *testing.T) (database.DB, *ExpiryIndex) {
	t.Helper()
	db, done, err := createRebuildTestDB()
	require.NoError(t, err)
	t.Cleanup(done)
	idx, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	require.NoError(t, db.Update(idx.Create))
	return db, idx
}

type heightOnlyChain struct{ ChainAccessor }

// Identical MuHash roots do not imply identical amount ordering.
func TestRebuildHeightOnlySourceNeedsJournals(t *testing.T) {
	db, idx := snapshotIndex(t)
	genesis, tip := createTestBlock(t, 0), createTestBlock(t, 1)
	tip.MsgBlock().Header.PrevBlock = *genesis.Hash()
	tx := tip.MsgBlock().Transactions[0]
	tx.TxIn[0].SignatureScript = []byte{1, 1}
	tx.TxOut[0].Value = 800
	tx.AddTxOut(wire.NewTxOut(400, []byte{0x51}))
	first := wire.OutPoint{Hash: tx.TxHash()}
	second := wire.OutPoint{Hash: tx.TxHash(), Index: 1}
	mock := &rebuildMockChain{
		bestHeight: 1,
		blocks:     map[int32]*btcutil.Block{0: genesis, 1: tip},
		utxos:      map[wire.OutPoint]int32{first: 1, second: 1},
	}
	idx.chain = heightOnlyChain{mock}
	require.NoError(t, idx.Init())
	rows, err := idx.ReapPrefixCandidates(1000, 10)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, second, rows[0].OutPoint)
	require.EqualValues(t, 400, rows[0].Amount)
	require.EqualValues(t, 800, rows[1].Amount)
	require.Equal(t, []int32{0, 1}, mock.spendJournalRequests)
	require.Zero(t, mock.forEachCalls)
	require.NotContains(t, readExpiryRecords(t, db)[string(bktExpiryMeta)], string(keyRebuildWriter))
}

func TestRebuildRejectsImpossibleSnapshots(t *testing.T) {
	for name, row := range map[string]safetyUTXO{
		"future":          {height: 6, amount: 1},
		"negative height": {height: -1, amount: 1},
		"negative amount": {height: 1, amount: -1},
		"overflow amount": {height: 1, amount: btcutil.MaxSatoshi + 1},
	} {
		t.Run(name, func(t *testing.T) {
			db, idx := snapshotIndex(t)
			tip := createTestBlock(t, 5)
			op := makeOutPoint(1, 0)
			source := &safetyMockChain{bestHeight: 5, blocks: map[int32]*btcutil.Block{5: tip}, utxos: map[wire.OutPoint]safetyUTXO{op: row}}
			idx.chain = source
			err := idx.tryFastRebuildOrFallback(5)
			var dbErr database.Error
			require.ErrorAs(t, err, &dbErr)
			require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
			require.Zero(t, source.spendJournalCalls)
			_, h, err := idx.IndexTip()
			require.NoError(t, err)
			require.EqualValues(t, -1, h)
			_, err = BuildShadowIndexFromUTXO(db, &chaincfg.ObtcRegTestParams,
				func(visit func(ShadowUTXO) error) error {
					return visit(ShadowUTXO{OutPoint: op, CreateHeight: row.height, Amount: row.amount})
				}, ShadowBuildOptions{ChainTipHeight: 5, ChainTipHash: tip.Hash()})
			require.ErrorAs(t, err, &dbErr)
			require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.Zero(t, stats.TotalUTXOs)
			require.EqualValues(t, -1, stats.TipHeight)
		})
	}
}

type changingSnapshot struct {
	*safetyMockChain
	startHash chainhash.Hash
}

func (s changingSnapshot) ForEachUTXOAtTip(_ int32, fn func(wire.OutPoint, int32, int64) error) (chainhash.Hash, error) {
	return s.startHash, s.ForEachUTXOWithAmount(fn)
}

func TestRebuildDetectsReplacedTip(t *testing.T) {
	_, idx := snapshotIndex(t)
	tip := createTestBlock(t, 5)
	src := &safetyMockChain{bestHeight: 5, blocks: map[int32]*btcutil.Block{5: tip},
		utxos: map[wire.OutPoint]safetyUTXO{makeOutPoint(12, 1): {height: 1, amount: 3}}}
	idx.chain = changingSnapshot{src, chainhash.Hash{44}}
	require.ErrorContains(t, idx.tryFastRebuildOrFallback(5), "snapshot")
	require.Zero(t, src.spendJournalCalls)
	stats, err := idx.AuditStats()
	require.NoError(t, err)
	require.EqualValues(t, -1, stats.TipHeight)
	require.Zero(t, stats.TotalUTXOs)
	idx.chain = changingSnapshot{src, *tip.Hash()}
	require.NoError(t, idx.tryFastRebuildOrFallback(5))
	stats, err = idx.AuditStats()
	require.NoError(t, err)
	require.EqualValues(t, 5, stats.TipHeight)
	require.EqualValues(t, 1, stats.TotalUTXOs)
}

func TestShadowReportsCleanupFailure(t *testing.T) {
	db, _ := snapshotIndex(t)
	sourceErr := errors.New("source interrupted")
	clearErr := errors.New("cleanup failed")
	wrapped := &rebuildCommitFaults{DB: db, fail: map[int]error{5: clearErr}}
	_, err := BuildShadowIndexFromUTXO(wrapped, &chaincfg.ObtcRegTestParams,
		func(visit func(ShadowUTXO) error) error {
			require.NoError(t, visit(ShadowUTXO{OutPoint: makeOutPoint(4, 0), CreateHeight: 1, Amount: 400}))
			return sourceErr
		}, ShadowBuildOptions{ChainTipHeight: 5, ChainTipHash: &chainhash.Hash{1}, BatchSize: 1})
	require.ErrorIs(t, err, sourceErr)
	require.ErrorIs(t, err, clearErr)
}

func TestRebuildRejectsOutOfRangePersistedTip(t *testing.T) {
	for _, h := range []int32{-2, math.MinInt32} {
		db, idx := snapshotIndex(t)
		require.NoError(t, db.Update(func(tx database.Tx) error { return dbPutTipHeightIndexed(tx, h) }))
		require.Error(t, idx.Init())
		_, _, err := idx.IndexTip()
		require.Error(t, err)
		_, err = idx.GetAccumulatorSnapshot()
		require.Error(t, err)
	}
}

func TestRebuildCannotPublishWithoutTipHash(t *testing.T) {
	db, idx := snapshotIndex(t)
	tip := createTestBlock(t, 5)
	source := &safetyMockChain{bestHeight: 5, blocks: map[int32]*btcutil.Block{5: tip},
		utxos: map[wire.OutPoint]safetyUTXO{makeOutPoint(12, 1): {height: 1, amount: 3}}}
	idx.chain = source
	require.NoError(t, idx.Init())
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().Bucket(bktExpiryMeta).Delete(keyAccumulatorTipHash)
	}))
	_, _, err := idx.IndexTip()
	require.ErrorContains(t, err, "tip hash")
	_, err = idx.GetAccumulatorSnapshot()
	require.ErrorContains(t, err, "tip hash")
	require.ErrorContains(t, idx.Init(), "tip hash")
}

func TestIncrementalCatchUpLastHeight(t *testing.T) {
	db, idx := snapshotIndex(t)
	const h = math.MaxInt32
	parent := chainhash.Hash{1}
	seedSafetyTip(t, db, idx, h-1, parent)
	root := NewMuHash().Digest()
	block := createTestBlockWithCommitment(t, h, &root)
	block.MsgBlock().Header.PrevBlock = parent
	source := &rebuildMockChain{bestHeight: h, blocks: map[int32]*btcutil.Block{h: block}}
	idx.chain = source
	require.NoError(t, idx.incrementalCatchUp(h-1, h))
	require.Equal(t, []int32{h}, source.blockRequests)
	require.Equal(t, []int32{h}, source.spendJournalRequests)
}

func TestShadowValidatesSnapshotBeforeClearing(t *testing.T) {
	db, idx := snapshotIndex(t)
	tip := createTestBlock(t, 1)
	seedSafetyTip(t, db, idx, 1, *tip.Hash())
	before, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	source := func(func(ShadowUTXO) error) error {
		t.Fatal("invalid options invoked the source")
		return nil
	}
	for _, opts := range []ShadowBuildOptions{
		{ChainTipHeight: -1, ChainTipHash: tip.Hash()},
		{ChainTipHeight: 1},
		{ChainTipHeight: 1, ChainTipHash: &chainhash.Hash{}},
	} {
		_, err := BuildShadowIndexFromUTXO(db, &chaincfg.ObtcRegTestParams, source, opts)
		require.Error(t, err)
		got, err := idx.GetAccumulatorSnapshot()
		require.NoError(t, err)
		require.Equal(t, before, got)
	}
}

func TestRebuildHeightOnlySourceKeepsProgress(t *testing.T) {
	db, idx := snapshotIndex(t)
	parent := chainhash.Hash{44}
	seedSafetyTip(t, db, idx, 100, parent)
	unavailable := errors.New("block not available")
	mock := &rebuildMockChain{
		bestHeight:  1800,
		blockErrors: map[int32]error{101: unavailable},
	}
	idx.chain = heightOnlyChain{mock}
	require.ErrorIs(t, idx.Init(), unavailable)
	require.False(t, idx.initialized)
	require.Equal(t, []int32{101}, mock.blockRequests)
	hash, height, err := idx.IndexTip()
	require.NoError(t, err)
	require.Equal(t, parent, *hash)
	require.EqualValues(t, 100, height)
}

type interruptAtJournal struct {
	*rebuildMockChain
	stop chan struct{}
}

func (c interruptAtJournal) FetchSpendJournal(b *btcutil.Block) ([]blockchain.SpentTxOut, error) {
	close(c.stop)
	return c.rebuildMockChain.FetchSpendJournal(b)
}

func TestIncrementalCatchUpInterruptAtJournal(t *testing.T) {
	db, idx := snapshotIndex(t)
	parent := chainhash.Hash{8}
	seedSafetyTip(t, db, idx, 1, parent)
	b := createTestBlock(t, 2)
	b.MsgBlock().Header.PrevBlock = parent
	stop := make(chan struct{})
	idx.SetInterrupt(stop)
	mock := &rebuildMockChain{bestHeight: 2, blocks: map[int32]*btcutil.Block{2: b}}
	idx.chain = interruptAtJournal{mock, stop}
	require.ErrorIs(t, idx.Init(), ErrRebuildInterrupted)
	hash, height, err := idx.IndexTip()
	require.NoError(t, err)
	require.Equal(t, parent, *hash)
	require.EqualValues(t, 1, height)
	idx.chain = mock
	idx.SetInterrupt(nil)
	require.NoError(t, idx.Init())
	hash, height, err = idx.IndexTip()
	require.NoError(t, err)
	require.Equal(t, *b.Hash(), *hash)
	require.EqualValues(t, 2, height)
}

// Change a checkpoint record inside the first write after scanning genesis.
// The change must roll back together with the rejected finalization.
type checkpointChange struct {
	database.DB
	change bool
	remove string
}

func (db *checkpointChange) Update(fn func(database.Tx) error) error {
	if !db.change {
		return db.DB.Update(fn)
	}
	db.change = false
	return db.DB.Update(func(tx database.Tx) error {
		if db.remove == "output" {
			// A later snapshot's first output cannot coexist with
			// an otherwise valid checkpoint at genesis.
			bucket := tx.Metadata().Bucket([]byte("utxosetv2"))
			if err := bucket.Put(make([]byte, 33), []byte{2, 1, 7, 0x51}); err != nil {
				return err
			}
		} else if db.remove != "" {
			if err := tx.Metadata().DeleteBucket([]byte(db.remove)); err != nil {
				return err
			}
		} else if err := tx.Metadata().Put([]byte("utxostateconsistency"), make([]byte, chainhash.HashSize)); err != nil {
			return err
		}
		return fn(tx)
	})
}

type shiftAfterScan struct {
	*blockchain.ExpiryChainAccessor
	db *checkpointChange
}

func (s shiftAfterScan) ForEachUTXOAtTip(h int32, fn func(wire.OutPoint, int32, int64) error) (chainhash.Hash, error) {
	hash, err := s.ExpiryChainAccessor.ForEachUTXOAtTip(h, fn)
	s.db.change = err == nil
	return hash, err
}

func TestRebuildRechecksNodeSnapshotOnPublish(t *testing.T) {
	for _, tc := range []struct{ name, bucket string }{
		{"checkpoint", ""}, {"reverse", "hashidx"}, {"forward", "heightidx"},
		{"UTXO table", "output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testRebuildRechecksSnapshot(t, tc.bucket)
		})
	}
}

func testRebuildRechecksSnapshot(t *testing.T, bucket string) {
	t.Helper()
	db, idx := snapshotIndex(t)
	chain, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: idx.params,
		TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
	})
	require.NoError(t, err)
	source := blockchain.NewExpiryChainAccessor(chain)
	store := &checkpointChange{DB: db, remove: bucket}
	idx.db = store
	idx.chain = shiftAfterScan{source, store}
	require.ErrorIs(t, idx.Init(), errRebuildSnapshot)
	require.False(t, store.change)
	require.False(t, idx.initialized)
	_, height, err := idx.IndexTip()
	require.NoError(t, err)
	require.EqualValues(t, -1, height)
	require.NoError(t, db.View(func(tx database.Tx) error {
		return blockchain.VerifyUTXOCheckpoint(tx, 0, *idx.params.GenesisHash)
	}))
	idx.SetChainAccessor(source)
	require.NoError(t, idx.Init())
	require.True(t, idx.initialized)
	hash, height, err := idx.IndexTip()
	require.NoError(t, err)
	require.Equal(t, *idx.params.GenesisHash, *hash)
	require.Zero(t, height)
}

func TestRebuildPreservesIndexOnStaleNodeCheckpoint(t *testing.T) {
	db, idx := snapshotIndex(t)
	chain, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: idx.params,
		TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
	})
	require.NoError(t, err)
	idx.SetChainAccessor(blockchain.NewExpiryChainAccessor(chain))
	require.NoError(t, idx.Init())
	before, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, *idx.params.GenesisHash, before.TipHash)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().Delete([]byte("utxostateconsistency"))
	}))
	require.ErrorIs(t, idx.tryFastRebuildOrFallback(0), errRebuildSnapshot)
	after, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, before, after)
}

// A block fetch and its journal read happen outside the write transaction.
// Advance or replace the index tip just before the catch-up writer starts.
type changeBeforeCatchUp struct {
	*rebuildMockChain
	change func() error
}

func (c changeBeforeCatchUp) FetchSpendJournal(b *btcutil.Block) ([]blockchain.SpentTxOut, error) {
	if err := c.change(); err != nil {
		return nil, err
	}
	return c.rebuildMockChain.FetchSpendJournal(b)
}

func TestIncrementalCatchUpRechecksIndex(t *testing.T) {
	for _, kind := range []string{"same height", "other height"} {
		t.Run(kind, func(t *testing.T) {
			db, idx, done := setupSafetyIndex(t)
			defer done()
			parent, _, _ := buildSafetyBlock(t, 1, chainhash.Hash{}, true)
			child, _, _ := buildSafetyBlock(t, 2, *parent.Hash(), true)
			replacement, _, _ := buildSafetyBlock(t, 1, chainhash.Hash{}, false)
			if kind == "other height" {
				replacement, _, _ = buildSafetyBlock(t, 2, *parent.Hash(), false)
			}
			require.NoError(t, db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, parent, nil) }))
			base := &rebuildMockChain{bestHeight: 2, blocks: map[int32]*btcutil.Block{2: child}}
			var expected AccumulatorSnapshot
			idx.chain = changeBeforeCatchUp{base, func() error {
				err := db.Update(func(tx database.Tx) error {
					if replacement.Height() == 1 {
						if err := idx.DisconnectBlock(tx, parent, nil); err != nil {
							return err
						}
					}
					return idx.ConnectBlock(tx, replacement, nil)
				})
				if err != nil {
					return err
				}
				expected, err = idx.GetAccumulatorSnapshot()
				return err
			}}
			err := idx.incrementalCatchUp(1, 2)
			require.ErrorContains(t, err, "expiry index at")
			require.Equal(t, []int32{2}, base.spendJournalRequests)
			after, err := idx.GetAccumulatorSnapshot()
			require.NoError(t, err)
			require.Equal(t, expected, after)
			require.Equal(t, *replacement.Hash(), after.TipHash)
			_, err = idx.AuditStats()
			require.NoError(t, err)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := idx.DisconnectBlock(tx, replacement, nil); err != nil {
					return err
				}
				if replacement.Height() == 1 {
					return idx.ConnectBlock(tx, parent, nil)
				}
				return nil
			}))
			idx.chain = base
			require.NoError(t, idx.incrementalCatchUp(1, 2))
			require.NoError(t, idx.CheckReapParent(*child.Hash(), 2))
			_, err = idx.AuditStats()
			require.NoError(t, err)
		})
	}
}

func TestShadowResetRecovery(t *testing.T) {
	for _, test := range []struct {
		name    string
		version uint16
		fail    int
	}{
		{"newer index", CurrentIndexVersion + 1, 0},
		{"reset marker", CurrentIndexVersion - 1, 1},
		{"first deletion", CurrentIndexVersion - 1, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			require.NoError(t, db.Update(func(tx database.Tx) error { return dbPutIndexVersion(tx, test.version) }))
			before := readExpiryRecords(t, db)
			failure := errors.New("stopped shadow reset")
			wrapped := &rebuildCommitFaults{DB: db, fail: map[int]error{test.fail: failure}}
			visited := false
			opts := ShadowBuildOptions{ChainTipHeight: 5, ChainTipHash: &chainhash.Hash{33}, BatchSize: 1}
			source := func(visit func(ShadowUTXO) error) error {
				visited = true
				return visit(ShadowUTXO{OutPoint: makeOutPoint(91, 0), CreateHeight: 2, Amount: 400})
			}
			stats, err := BuildShadowIndexFromUTXO(wrapped, idx.params, source, opts)
			require.False(t, visited)
			require.Nil(t, stats)
			if test.fail == 0 {
				require.ErrorContains(t, err, "newer")
				require.Equal(t, before, readExpiryRecords(t, db))
				return
			}
			require.ErrorIs(t, err, failure)
			if test.fail == 1 {
				require.Equal(t, before, readExpiryRecords(t, db))
			} else {
				_, err = idx.GetStats()
				require.ErrorIs(t, err, errIndexClearing)
				_, tip, err := idx.IndexTip()
				require.NoError(t, err)
				require.EqualValues(t, -1, tip)
			}
			stats, err = BuildShadowIndexFromUTXO(db, idx.params, source, opts)
			require.NoError(t, err)
			require.True(t, visited)
			require.EqualValues(t, 1, stats.IndexedUTXOs)
			audit, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, 1, audit.TotalUTXOs)
			require.Equal(t, opts.ChainTipHeight, audit.TipHeight)
		})
	}
}

func TestShadowResetPreservesPartialNodeState(t *testing.T) {
	for _, name := range []string{"utxoset", "hashidx", "heightidx", "spendjournal", "utxosetversion", "spendjournalversion", "utxostateconsistency"} {
		t.Run(name, func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				switch name {
				case "utxosetversion", "spendjournalversion", "utxostateconsistency":
					return tx.Metadata().Put([]byte(name), []byte{1, 0, 0, 0})
				default:
					_, err := tx.Metadata().CreateBucket([]byte(name))
					return err
				}
			}))
			before := readExpiryRecords(t, db)
			source := func(visit func(ShadowUTXO) error) error {
				return errors.New("source opened before checking destination")
			}
			opts := ShadowBuildOptions{ChainTipHeight: 5, ChainTipHash: &chainhash.Hash{33}, BatchSize: 1}
			stats, err := BuildShadowIndexFromUTXO(db, idx.params, source, opts)
			require.Nil(t, stats)
			require.ErrorContains(t, err, "node database")
			require.Equal(t, before, readExpiryRecords(t, db))
		})
	}
}

func TestReindexSourceAtCommit(t *testing.T) {
	for _, mode := range []string{"explicit", "upgrade"} {
		t.Run(mode, func(t *testing.T) {
			db, idx := snapshotIndex(t)
			chain, err := blockchain.New(&blockchain.Config{
				DB: db, ChainParams: idx.params, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
			})
			require.NoError(t, err)
			source := blockchain.NewExpiryChainAccessor(chain)
			idx.SetChainAccessor(source)
			require.NoError(t, idx.Init())
			if mode == "upgrade" {
				require.NoError(t, db.Update(func(tx database.Tx) error {
					return dbPutIndexVersion(tx, CurrentIndexVersion-1)
				}))
			}
			before := readExpiryRecords(t, db)
			store := &checkpointChange{DB: db, change: true}
			idx, err = NewExpiryIndex(store, idx.params)
			require.NoError(t, err)
			if mode == "explicit" {
				idx.RequestReindex()
				require.ErrorContains(t, idx.Init(), "chain accessor")
			}
			idx.SetChainAccessor(source)
			stop := make(chan struct{})
			close(stop)
			idx.SetInterrupt(stop)
			require.ErrorIs(t, idx.Init(), ErrRebuildInterrupted)
			require.True(t, store.change)
			idx.SetInterrupt(nil)
			require.ErrorContains(t, idx.Init(), "verify expiry rebuild source")
			require.False(t, store.change)
			require.Equal(t, before, readExpiryRecords(t, db))
			require.NoError(t, idx.Init())
			require.False(t, idx.reindexOnInit)
			hash, height, err := idx.IndexTip()
			require.NoError(t, err)
			require.Zero(t, height)
			require.Equal(t, idx.params.GenesisHash, hash)
			require.NoError(t, idx.Init())
		})
	}
}

func TestFastRebuildSourceAtReset(t *testing.T) {
	for _, tc := range []struct{ name, bucket string }{
		{"checkpoint", ""}, {"reverse", "hashidx"}, {"forward", "heightidx"},
		{"UTXO table", "output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, idx := snapshotIndex(t)
			chain, err := blockchain.New(&blockchain.Config{
				DB: db, ChainParams: idx.params, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
			})
			require.NoError(t, err)
			idx.SetChainAccessor(blockchain.NewExpiryChainAccessor(chain))
			require.NoError(t, idx.Init())
			before := readExpiryRecords(t, db)

			// A restored checkpoint changed after selecting the source but
			// before the writer could invalidate the last working index.
			store := &checkpointChange{DB: db, change: true, remove: tc.bucket}
			idx.db = store
			err = idx.tryFastRebuildOrFallback(0)
			require.ErrorIs(t, err, errRebuildSnapshot)
			require.False(t, store.change)
			require.Equal(t, before, readExpiryRecords(t, db))
			require.NoError(t, idx.tryFastRebuildOrFallback(0))
			require.Equal(t, before, readExpiryRecords(t, db))
		})
	}
}

// An amount-aware source without ForEachUTXOAtTip does not return the
// block used for the scan. The same height may change while we iterate.
func TestRebuildAmountSourceBranch(t *testing.T) {
	for _, test := range []string{"same height", "missing before scan", "missing after scan"} {
		t.Run(test, func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			before := readExpiryRecords(t, db)
			source := oneRowSnapshot(t)
			idx.chain = source
			newBlock := createTestBlock(t, 5)
			newBlock.MsgBlock().Header.Nonce++
			require.NotEqual(t, *source.blocks[5].Hash(), *newBlock.Hash())
			unavailable := errors.New("tip no longer available")
			hide := func() { source.blockErrors = map[int32]error{5: unavailable} }
			switch test {
			case "same height":
				source.forEachAfter = func(int) { source.blocks[5] = newBlock }
			case "missing before scan":
				hide()
			case "missing after scan":
				source.forEachAfter = func(int) { hide() }
			}

			err := idx.tryFastRebuildOrFallback(5)
			require.ErrorIs(t, err, errRebuildSnapshot)
			require.Empty(t, source.spendJournalRequests)
			if test != "same height" {
				require.ErrorIs(t, err, unavailable)
			}
			if test == "missing before scan" {
				require.Zero(t, source.forEachCalls)
				require.Equal(t, before, readExpiryRecords(t, db))
			} else {
				require.Equal(t, 1, source.forEachCalls)
				stats, err := idx.AuditStats()
				require.NoError(t, err)
				require.EqualValues(t, -1, stats.TipHeight)
				require.Zero(t, stats.TotalUTXOs)
			}
			source.blockErrors, source.forEachAfter = nil, nil
			require.NoError(t, idx.tryFastRebuildOrFallback(5))
			require.NoError(t, idx.CheckReapParent(*source.blocks[5].Hash(), 5))
		})
	}
}
