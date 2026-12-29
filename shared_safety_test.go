// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/stretchr/testify/require"
)

func TestSharedSelection(t *testing.T) {
	base := config{SharedOptions: SharedOptions{SharedUTXO: true}, DataDir: t.TempDir(), DbType: "ffldb", Prune: 1536, ExpiryIndex: true, NoCFilters: true}
	require.NoError(t, base.checkShared(&obtcTestNetParams))
	require.NoError(t, base.checkShared(&obtcRegTestParams))
	for _, net := range []*params{&mainNetParams, &obtcMainNetParams, &obtcMainNet72hParams, nil} {
		require.Error(t, base.checkShared(net))
	}
	for _, change := range []func(*config){
		func(c *config) { c.DataDir = defaultDataDir }, func(c *config) { c.DbType = "memdb" },
		func(c *config) { c.Prune = 1535 }, func(c *config) { c.ExpiryIndex = false },
		func(c *config) { c.NoCFilters = false }, func(c *config) { c.Generate = true },
		func(c *config) { c.DropTxIndex = true }, func(c *config) { c.DropCfIndex = true },
		func(c *config) { c.ReindexExpiry = true }, func(c *config) { c.DisableCheckpoints = true },
	} {
		c := base
		change(&c)
		require.Error(t, c.checkShared(&obtcTestNetParams))
	}
	p := filepath.Join(t.TempDir(), "existing")
	_, err := sharedutxo.Open(p, &chaincfg.ObtcMainNetParams)
	require.Error(t, err)
	require.NoDirExists(t, p)
	require.NoError(t, os.Mkdir(p, 0700))
	file := filepath.Join(p, "keep")
	require.NoError(t, os.WriteFile(file, []byte("original"), 0600))
	_, err = sharedutxo.Open(p, &chaincfg.ObtcRegTestParams)
	require.Error(t, err)
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "original", string(data))
}

func TestSharedRejectSnapshotMarkers(t *testing.T) {
	args := sharedArgs(t, true)
	withRestartNode(t, args, func(s *server) {
		generateRestartBlocks(t, s, 2)
	})
	dir := blockDbPath(cfg.DbType)
	const snapshot = "obtc-test-snapshot-v1"
	path := filepath.Join(dir, snapshot)
	require.NoError(t, os.WriteFile(path, []byte{1}, 0600))
	_, err := cfg.openConfiguredDB(nil)
	require.ErrorContains(t, err, "test snapshot database")
	require.NoError(t, os.Remove(path))
	db, err := cfg.openConfiguredDB(nil)
	require.NoError(t, err)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().Put([]byte(snapshot), []byte{1})
	}))
	require.NoError(t, db.Close())
	_, err = cfg.openConfiguredDB(nil)
	require.ErrorContains(t, err, "test snapshot database")
}

func TestSharedJournalGuard(t *testing.T) {
	// Reach a real REAP using the generator. Damage only the transaction
	// input to the rollback callback. The underlying database must not move.
	args := sharedArgs(t, true)
	var expected sharedResult
	withRestartNode(t, args, func(s *server) {
		b := mineSharedTestBlocks(t, s, 145)
		expected = sharedRead(t, s)
		spent, err := s.chain.FetchSpendJournal(b)
		require.NoError(t, err)
		require.NotEmpty(t, spent)
		for _, change := range []func(*blockchain.SpentTxOut){
			func(c *blockchain.SpentTxOut) { c.Amount-- },
			func(c *blockchain.SpentTxOut) { c.PkScript = []byte{0x51} },
			func(c *blockchain.SpentTxOut) { c.IsCoinBase = !c.IsCoinBase },
			func(c *blockchain.SpentTxOut) { c.Height++ },
		} {
			wrong := append([]blockchain.SpentTxOut(nil), spent...)
			change(&wrong[0])
			err := s.db.Update(func(tx database.Tx) error { return s.expiryIndex.DisconnectBlock(tx, b, wrong) })
			require.ErrorContains(t, err, "does not restore the parent")
			require.Equal(t, expected, sharedRead(t, s))
		}
		err = s.db.Update(func(tx database.Tx) error { return s.expiryIndex.DisconnectBlock(tx, b, nil) })
		require.ErrorContains(t, err, "spend journal")
		require.Equal(t, expected, sharedRead(t, s))
	})
	withRestartNode(t, args, func(s *server) { require.Equal(t, expected, sharedRead(t, s)) })
}

type sharedFailure struct {
	*expiryindex.SharedManager
	connect, detach error
}

func (f *sharedFailure) ConnectBlock(tx database.Tx, b *btcutil.Block, spent []blockchain.SpentTxOut) error {
	if err := f.SharedManager.ConnectBlock(tx, b, spent); err != nil {
		return err
	}
	return f.connect
}
func (f *sharedFailure) DisconnectBlock(tx database.Tx, b *btcutil.Block, spent []blockchain.SpentTxOut) error {
	if err := f.SharedManager.DisconnectBlock(tx, b, spent); err != nil {
		return err
	}
	return f.detach
}

func newSharedChain(db database.DB, f *sharedFailure) (*server, error) {
	p := &chaincfg.ObtcRegTestParams
	idx, err := expiryindex.NewExpiryIndex(db, p)
	if err != nil {
		return nil, err
	}
	f.SharedManager = &expiryindex.SharedManager{ExpiryIndex: idx}
	c, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: p, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
		IndexManager: f, ReapPrefixSource: idx, Prune: 1536 << 20,
		IndexManagerSetup: func(c *blockchain.BlockChain) error {
			idx.SetChainAccessor(blockchain.NewExpiryChainAccessor(c))
			return nil
		},
	})
	if err != nil {
		return nil, err
	}
	return &server{db: db, chain: c, expiryIndex: idx, chainParams: p}, nil
}

func TestSharedAbort(t *testing.T) {
	var first, second *btcutil.Block
	withRestartNode(t, sharedArgs(t, false), func(s *server) {
		first = generateRestartBlocks(t, s, 1)
		second = generateRestartBlocks(t, s, 1)
	})
	for _, disconnect := range []bool{false, true} {
		dst := filepath.Join(t.TempDir(), "lab")
		db, err := sharedutxo.Open(dst, &chaincfg.ObtcRegTestParams)
		require.NoError(t, err)
		f := new(sharedFailure)
		s, err := newSharedChain(db, f)
		require.NoError(t, err)
		_, _, err = s.chain.ProcessBlock(btcutil.NewBlock(first.MsgBlock().Copy()), blockchain.BFNone)
		require.NoError(t, err)
		expected := sharedRead(t, s)
		fault := errors.New("final shared transaction failure")
		if disconnect {
			f.detach = fault
			err = s.chain.InvalidateBlock(first.Hash())
		} else {
			f.connect = fault
			_, _, err = s.chain.ProcessBlock(btcutil.NewBlock(second.MsgBlock().Copy()), blockchain.BFNone)
		}
		require.ErrorIs(t, err, fault)
		require.Equal(t, expected, sharedRead(t, s))
		require.NoError(t, db.Close())
		db, err = sharedutxo.Open(dst, &chaincfg.ObtcRegTestParams)
		require.NoError(t, err)
		s, err = newSharedChain(db, new(sharedFailure))
		require.NoError(t, err)
		require.Equal(t, expected, sharedRead(t, s))
		require.NoError(t, db.Close())
	}
}

func TestSharedCorruption(t *testing.T) {
	// Each subtest owns its own store. Delete or damage only that fixture.
	for _, what := range []string{"page", "route", "guard", "old guard", "old guard bit", "old journal", "accumulator", "counter", "checkpoint", "mixed", "secondary", "old script", "missing best"} {
		t.Run(what, func(t *testing.T) {
			var dst string
			var first *btcutil.Block
			withRestartNode(t, sharedArgs(t, true), func(s *server) {
				first = generateRestartBlocks(t, s, 1)
				generateRestartBlocks(t, s, 2)
				dst = blockDbPath(cfg.DbType)
			})
			p := &chaincfg.ObtcRegTestParams
			db, err := sharedutxo.Open(dst, p)
			require.NoError(t, err)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				meta := tx.Metadata()
				idx := meta.Bucket([]byte("expiry-meta"))
				switch what {
				case "page":
					b := meta.Bucket([]byte("shared-coins-by-height-v1"))
					cur := b.Cursor()
					require.True(t, cur.First())
					return b.Delete(bytes.Clone(cur.Key()))
				case "route":
					b := meta.Bucket([]byte("shared-heights-by-tx-prefix-v1"))
					cur := b.Cursor()
					require.True(t, cur.First())
					return b.Delete(bytes.Clone(cur.Key()))
				case "guard":
					return meta.Bucket([]byte("shared-undo-guards-v1")).Delete(idx.Get([]byte("accumulator-tip-hash")))
				case "old guard":
					return meta.Bucket([]byte("shared-undo-guards-v1")).Delete(first.Hash()[:])
				case "old guard bit":
					b := meta.Bucket([]byte("shared-undo-guards-v1"))
					v := bytes.Clone(b.Get(first.Hash()[:]))
					require.Len(t, v, 64)
					v[0] ^= 1
					return b.Put(first.Hash()[:], v)
				case "old journal":
					return meta.Bucket([]byte("spendjournal")).Put(first.Hash()[:], []byte{1})
				case "accumulator":
					return idx.Delete([]byte("accumulator-state"))
				case "counter":
					return idx.Put([]byte("stats-total-utxos"), make([]byte, 8))
				case "checkpoint":
					return meta.Delete([]byte("utxostateconsistency"))
				case "mixed":
					return meta.Bucket([]byte("utxosetv2")).Put([]byte("legacy"), []byte{1})
				case "secondary":
					_, err := meta.CreateBucket([]byte("expiry-to-outpoints"))
					return err
				case "old script":
					// A structurally valid, correctly checksummed page with a changed
					// script still has the same expiry commitment. The page audit must
					// catch it even when the changed output is outside the tip block.
					var old sharedutxo.Coin
					err := sharedutxo.Scan(tx, 1, 1, func(_ int32, rows []sharedutxo.Coin) (bool, error) { old = rows[0]; return false, nil })
					if err != nil {
						return err
					}
					b := sharedutxo.NewBatch(tx)
					if _, err := b.Spend(old.Point, &old); err != nil {
						return err
					}
					old.Script = []byte{0x51}
					if err := b.Add(old); err != nil {
						return err
					}
					_, err = b.Apply(expiryindex.NewMuHash())
					return err
				case "missing best":
					return meta.Delete([]byte("chainstate"))
				}
				return errors.New("unknown fixture")
			}))
			require.NoError(t, db.Close())
			db, err = sharedutxo.Open(dst, p)
			require.NoError(t, err)
			_, err = newSharedChain(db, new(sharedFailure))
			require.Error(t, err)
			if what == "old guard" {
				require.ErrorContains(t, err, "missing shared rollback guard")
			}
			if what == "old guard bit" {
				require.ErrorContains(t, err, "block or spend journal checksum mismatch")
			}
			if what == "old journal" {
				require.ErrorContains(t, err, "corrupt spend information")
			}
			if what == "old script" {
				require.ErrorContains(t, err, "shared audit failed")
			}
			require.NoError(t, db.Close())
		})
	}
}

// A deep detach must check every parent in the provisional view. Failure
// at an older block must not even detach the valid blocks above it.
func TestSharedRollbackPreflight(t *testing.T) {
	args := sharedArgs(t, true)
	var expected sharedResult
	withRestartNode(t, args, func(s *server) {
		b := generateRestartBlocks(t, s, 2)
		parent := sharedRead(t, s)
		target := generateRestartBlocks(t, s, 1)
		generateRestartBlocks(t, s, 4)
		expected = sharedRead(t, s)
		var original []byte
		setGuard := func(change func([]byte) []byte) {
			t.Helper()
			require.NoError(t, s.db.Update(func(tx database.Tx) error {
				bucket := tx.Metadata().Bucket([]byte("shared-undo-guards-v1"))
				k := target.Hash()[:]
				return bucket.Put(k, change(bytes.Clone(bucket.Get(k))))
			}))
		}
		setGuard(func(p []byte) []byte {
			require.Len(t, p, 64)
			original = bytes.Clone(p)
			p[0] ^= 1
			return p
		})
		err := s.chain.InvalidateBlock(target.Hash())
		require.ErrorContains(t, err, "does not restore the parent")
		var rule blockchain.RuleError
		require.False(t, errors.As(err, &rule))
		require.Equal(t, expected, sharedRead(t, s))
		setGuard(func([]byte) []byte { return original })
		require.NoError(t, s.chain.InvalidateBlock(target.Hash()))
		require.Equal(t, *b.Hash(), s.chain.BestSnapshot().Hash)
		require.Equal(t, parent, sharedRead(t, s))
		require.NoError(t, s.chain.ReconsiderBlock(target.Hash()))
		require.Equal(t, expected, sharedRead(t, s))
	})
	withRestartNode(t, args, func(s *server) { require.Equal(t, expected, sharedRead(t, s)) })
}

// Preserve a journal's valid serialization and alter just the coinbase
// flag of the first expired output. An ordinary decode must still work.
// The shared guard must reject that record before publishing a reopened
// node, even when the changed journal precedes the tip.
func TestSharedRetainedUndo(t *testing.T) {
	args := sharedArgs(t, true)
	var block *btcutil.Block
	var dst string
	var expected sharedResult
	withRestartNode(t, args, func(s *server) {
		block = mineSharedTestBlocks(t, s, 145)
		generateRestartBlocks(t, s, 2)
		expected = sharedRead(t, s)
		dst = blockDbPath(cfg.DbType)
	})
	open := func() database.DB {
		t.Helper()
		db, err := sharedutxo.Open(dst, &chaincfg.ObtcRegTestParams)
		require.NoError(t, err)
		return db
	}
	db := open()
	var saved []byte
	require.NoError(t, db.Update(func(tx database.Tx) error {
		bucket := tx.Metadata().Bucket([]byte("spendjournal"))
		key := block.Hash()[:]
		saved = bytes.Clone(bucket.Get(key))
		before, err := blockchain.FetchSpendJournalInTx(tx, block)
		require.NoError(t, err)
		require.Len(t, before, 1)
		require.True(t, before[0].IsCoinBase)
		require.EqualValues(t, 1, before[0].Height)
		bad := bytes.Clone(saved)
		require.Equal(t, byte(3), bad[0])
		bad[0] = 2
		require.NoError(t, bucket.Put(key, bad))
		after, err := blockchain.FetchSpendJournalInTx(tx, block)
		require.NoError(t, err)
		before[0].IsCoinBase = false
		require.Equal(t, before, after)
		return nil
	}))
	require.NoError(t, db.Close())
	db = open()
	_, err := newSharedChain(db, new(sharedFailure))
	require.ErrorContains(t, err, "block or spend journal checksum mismatch")
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().Bucket([]byte("spendjournal")).Put(block.Hash()[:], saved)
	}))
	require.NoError(t, db.Close())
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, expected, sharedRead(t, s))
		require.NoError(t, s.chain.InvalidateBlock(block.Hash()))
		require.EqualValues(t, 144, s.chain.BestSnapshot().Height)
		require.NoError(t, s.chain.ReconsiderBlock(block.Hash()))
		require.Equal(t, expected, sharedRead(t, s))
	})
}
