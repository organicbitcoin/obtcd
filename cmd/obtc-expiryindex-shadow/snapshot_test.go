// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/cmd/internal/rehearsal"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// Use a local regression database and no daemon.
func shadowFixture(t *testing.T, mutate func(database.Tx) error) *config {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "source")
	params := chaincfg.RegressionNetParams
	db, err := database.Create("ffldb", path, params.Net)
	require.NoError(t, err)
	_, err = blockchain.New(&blockchain.Config{
		DB: db, ChainParams: &params, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 1 << 20,
	})
	require.NoError(t, err)
	if mutate != nil {
		require.NoError(t, db.Update(mutate))
	}
	require.NoError(t, db.Close())
	cfg, err := parseConfig(io.Discard, []string{
		"--dbnet=regtest", "--source-dbpath=" + path,
		"--index-dbpath=" + filepath.Join(root, "index"),
		"--fork-height=0", "--fork-hash=" + params.GenesisHash.String(),
	})
	require.NoError(t, err)
	return cfg
}

func TestShadowSourceCheckpoint(t *testing.T) {
	for _, tc := range []string{"missing", "stale", "malformed", "migrating", "future", "no table", "no reverse mapping", "later table"} {
		t.Run(tc, func(t *testing.T) {
			cfg := shadowFixture(t, func(tx database.Tx) error {
				key := []byte("utxostateconsistency")
				switch tc {
				case "migrating":
					return tx.Metadata().Put([]byte("utxosetversion"), []byte{1, 0, 0, 0})
				case "future":
					return tx.Metadata().Put([]byte("utxosetversion"), []byte{3, 0, 0, 0})
				case "no table":
					return tx.Metadata().DeleteBucket([]byte("utxosetv2"))
				case "later table":
					b := tx.Metadata().Bucket([]byte("utxosetv2"))
					return b.Put(make([]byte, 33), []byte{2, 1, 7, 0x51})
				case "no reverse mapping":
					return tx.Metadata().DeleteBucket([]byte("hashidx"))
				case "missing":
					return tx.Metadata().Delete(key)
				case "stale":
					return tx.Metadata().Put(key, make([]byte, 32))
				}
				return tx.Metadata().Put(key, []byte{1})
			})
			_, err := run(io.Discard, cfg)
			require.Error(t, err)
			_, err = os.Stat(cfg.IndexDBPath)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestShadowRefusesUnrelatedDestination(t *testing.T) {
	cfg := shadowFixture(t, nil)
	require.NoError(t, os.MkdirAll(cfg.IndexDBPath, 0700))
	keep := filepath.Join(cfg.IndexDBPath, "keep")
	require.NoError(t, os.WriteFile(keep, []byte("untouched"), 0600))
	_, err := run(io.Discard, cfg)
	require.Error(t, err)
	files, err := os.ReadDir(cfg.IndexDBPath)
	require.NoError(t, err)
	require.Len(t, files, 1)
	data, err := os.ReadFile(keep)
	require.NoError(t, err)
	require.Equal(t, "untouched", string(data))
}

func TestShadowDisjointPaths(t *testing.T) {
	cfg := shadowFixture(t, nil)
	base := filepath.Dir(cfg.SourceDBPath)
	index := cfg.IndexDBPath
	require.NoError(t, validateStorage(cfg))
	for _, dest := range []string{
		cfg.SourceDBPath,
		filepath.Join(cfg.SourceDBPath, "subdir", "missing"),
		base,
	} {
		cfg.IndexDBPath = dest
		cfg.ResetIndex = true
		require.ErrorContains(t, validateStorage(cfg), "disjoint")
	}
	cfg.IndexDBPath = index
	for _, out := range []string{
		filepath.Join(index, "report.json"),
		filepath.Join(cfg.SourceDBPath, "report.json"),
		filepath.Join(cfg.SourceDBPath, "metadata", "CURRENT"),
		index,
	} {
		cfg.OutPath = out
		require.ErrorContains(t, validateStorage(cfg), "report path")
	}
	cfg.OutPath = filepath.Join(base, "report.json")
	require.NoError(t, validateStorage(cfg))
}

func TestShadowResolvesAliases(t *testing.T) {
	cfg := shadowFixture(t, nil)
	base := filepath.Dir(cfg.SourceDBPath)
	link := filepath.Join(base, "alias")
	if err := os.Symlink(cfg.SourceDBPath, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	index := cfg.IndexDBPath
	for _, dest := range []string{link, filepath.Join(link, "subdir", "missing")} {
		cfg.IndexDBPath = dest
		require.ErrorContains(t, validateStorage(cfg), "disjoint")
	}
	cfg.IndexDBPath = index
	cfg.OutPath = filepath.Join(link, "output")
	require.ErrorContains(t, validateStorage(cfg), "report path")
	cfg.OutPath = filepath.Join(base, "alias.json")
	require.NoError(t, os.Symlink(filepath.Join(base, "future.json"), cfg.OutPath))
	require.Error(t, validateStorage(cfg))
}

func TestShadowRebuildKeepsFiles(t *testing.T) {
	cfg := shadowFixture(t, nil)
	cfg.OutPath = filepath.Join(filepath.Dir(cfg.IndexDBPath), "report.json")
	first, err := run(io.Discard, cfg)
	require.NoError(t, err)
	require.EqualValues(t, 0, first.Build.ChainTipHeight)
	require.Equal(t, cfg.ForkHash, first.Build.ChainTipHash)
	keep := filepath.Join(cfg.IndexDBPath, "keep")
	require.NoError(t, os.WriteFile(keep, []byte("untouched"), 0600))
	_, err = run(io.Discard, cfg)
	require.ErrorContains(t, err, "--reset-index")
	cfg.ResetIndex = true
	second, err := run(io.Discard, cfg)
	require.NoError(t, err)
	require.Equal(t, first.SourceBestHash, second.SourceBestHash)
	require.Equal(t, first.Build.IndexedUTXOs, second.Build.IndexedUTXOs)
	data, err := os.ReadFile(keep)
	require.NoError(t, err)
	require.Equal(t, "untouched", string(data))

	// A report replaces the directory entry, leaving any hard link
	// to an unrelated file intact.
	if err := os.Link(keep, cfg.OutPath); err == nil {
		require.NoError(t, rehearsal.Publish(cfg.OutPath, struct{}{}, io.Discard))
		data, err = os.ReadFile(keep)
		require.NoError(t, err)
		require.Equal(t, "untouched", string(data))
	}
}

func TestShadowResetRefusesUnrelatedDestination(t *testing.T) {
	cfg := shadowFixture(t, nil)
	cfg.ResetIndex = true
	cfg.IndexDBPath = t.TempDir()
	keep := filepath.Join(cfg.IndexDBPath, "keep")
	require.NoError(t, os.WriteFile(keep, []byte("content"), 0600))
	_, err := run(io.Discard, cfg)
	require.ErrorContains(t, err, "unrecognized shadow")
	data, err := os.ReadFile(keep)
	require.NoError(t, err)
	require.Equal(t, "content", string(data))
}

func TestShadowRejectsNodeDatabaseEvenWithMarker(t *testing.T) {
	source := shadowFixture(t, nil)
	other := shadowFixture(t, nil)
	source.IndexDBPath = other.SourceDBPath
	source.ResetIndex = true
	marker := filepath.Join(source.IndexDBPath, shadowMarker)
	require.NoError(t, os.WriteFile(marker, nil, 0600))
	_, err := run(io.Discard, source)
	require.ErrorContains(t, err, "node database")
	// The second node database is still a usable source.
	_, err = run(io.Discard, other)
	require.NoError(t, err)
}

func TestShadowHeightBounds(t *testing.T) {
	for _, opt := range []string{
		"--fork-height=2147483648", "--fork-height=2147483647",
		"--benchmark-height=-1", "--benchmark-height=2147483648",
	} {
		_, err := parseConfig(io.Discard, []string{
			"--source-dbpath=source", "--index-dbpath=index", "--fork-height=0",
			"--fork-hash=" + chaincfg.RegressionNetParams.GenesisHash.String(), opt,
		})
		require.Error(t, err, opt)
	}
}

func TestShadowResetDuringSourceMigration(t *testing.T) {
	cfg := shadowFixture(t, nil)
	first, err := run(io.Discard, cfg)
	require.NoError(t, err)
	cfg.ResetIndex = true
	net := chaincfg.RegressionNetParams.Net
	setVersion := func(version byte) {
		t.Helper()
		db, err := database.Open(cfg.DBType, cfg.SourceDBPath, net)
		require.NoError(t, err)
		require.NoError(t, db.Update(func(tx database.Tx) error {
			return tx.Metadata().Put([]byte("utxosetversion"), []byte{version, 0, 0, 0})
		}))
		require.NoError(t, db.Close())
	}
	setVersion(1)
	report, err := run(io.Discard, cfg)
	require.ErrorContains(t, err, "migration")
	require.Nil(t, report)
	db, err := database.Open(cfg.DBType, cfg.IndexDBPath, net)
	require.NoError(t, err)
	idx, err := expiryindex.NewExpiryIndex(db, &chaincfg.ObtcMainNetParams)
	require.NoError(t, err)
	hash, height, err := idx.IndexTip()
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.Equal(t, first.SourceBestHash, hash.String())
	require.Zero(t, height)
	setVersion(2)
	report, err = run(io.Discard, cfg)
	require.NoError(t, err)
	require.Equal(t, first.SourceBestHash, report.SourceBestHash)
}
