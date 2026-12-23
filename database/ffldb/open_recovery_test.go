// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestFlatFilePath(t *testing.T) {
	p := &chaincfg.ObtcRegTestParams
	for _, dir := range []string{"plain", "blocks [run 2]", "unclosed [", "年度 [1]"} {
		t.Run(dir, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), dir)
			db, err := database.Create(dbType, path, p.Net)
			require.NoError(t, err)
			b := btcutil.NewBlock(p.GenesisBlock)
			require.NoError(t, db.Update(func(tx database.Tx) error { return tx.StoreBlock(b) }))
			require.NoError(t, db.Close())
			db, err = database.Open(dbType, path, p.Net)
			require.NoError(t, err)
			defer db.Close()
			raw, err := b.Bytes()
			require.NoError(t, err)
			err = db.View(func(tx database.Tx) error {
				got, err := tx.FetchBlock(b.Hash())
				if err != nil {
					return err
				}
				require.Equal(t, raw, got)
				return nil
			})
			require.NoError(t, err)
		})
	}
}

func TestFlatFileScan(t *testing.T) {
	path := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(path, "other.txt"), []byte{1}, 0600))
	first, last, n, err := scanBlockFiles(path)
	require.NoError(t, err)
	require.Equal(t, []int{-1, -1, 0}, []int{first, last, int(n)})
	for _, file := range []struct {
		id   uint32
		data string
	}{{999999999, "old"}, {1000000000, "recent"}} {
		require.NoError(t, os.WriteFile(blockFilePath(path, file.id), []byte(file.data), 0600))
	}
	first, last, n, err = scanBlockFiles(path)
	require.NoError(t, err)
	require.Equal(t, []int{999999999, 1000000000, 6}, []int{first, last, int(n)})
	for _, name := range []string{"bad.fdb", "-00000001.fdb", "4294967296.fdb", "01.fdb", "000000001.fdb"} {
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			if name == "000000001.fdb" {
				require.NoError(t, os.Mkdir(filepath.Join(tmp, name), 0700))
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(tmp, name), nil, 0600))
			}
			_, _, _, err := scanBlockFiles(tmp)
			require.Error(t, err)
		})
	}
}

func TestFlatFileMissingMetadata(t *testing.T) {
	p := &chaincfg.ObtcRegTestParams
	for _, mode := range []string{"open", "create", "open with empty metadata", "create with empty metadata"} {
		t.Run(mode, func(t *testing.T) {
			path := t.TempDir()
			file := blockFilePath(path, 0)
			original := []byte("existing block bytes")
			require.NoError(t, os.WriteFile(file, original, 0600))
			meta := filepath.Join(path, metadataDbName)
			if mode == "open with empty metadata" || mode == "create with empty metadata" {
				require.NoError(t, os.Mkdir(meta, 0700))
			}
			op := database.Open
			if mode == "create" || mode == "create with empty metadata" {
				op = database.Create
			}
			db, err := op(dbType, path, p.Net)
			if db != nil {
				require.NoError(t, db.Close())
			}
			var failure database.Error
			require.ErrorAs(t, err, &failure)
			if mode == "create with empty metadata" {
				require.Equal(t, database.ErrDbExists, failure.ErrorCode)
			} else {
				require.Equal(t, database.ErrCorruption, failure.ErrorCode)
			}
			got, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, original, got)
			require.NoFileExists(t, filepath.Join(meta, "CURRENT"))
		})
	}
	t.Run("duplicate create", func(t *testing.T) {
		path := t.TempDir()
		db, err := database.Create(dbType, path, p.Net)
		require.NoError(t, err)
		require.NoError(t, db.Close())
		db, err = database.Create(dbType, path, p.Net)
		require.Nil(t, db)
		var dberr database.Error
		require.ErrorAs(t, err, &dberr)
		require.Equal(t, database.ErrDbExists, dberr.ErrorCode)
	})
}

func TestFlatFileOpenRetry(t *testing.T) {
	for _, tc := range []string{"bad filename", "missing tail", "short tail"} {
		t.Run(tc, func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			require.NoError(t, f.db.Close())
			f.db = nil
			last := blockFilePath(f.path, uint32(len(f.blocks)-1))
			b, err := os.ReadFile(last)
			require.NoError(t, err)
			extra := filepath.Join(f.path, "z.fdb")
			if tc == "bad filename" {
				require.NoError(t, os.WriteFile(extra, nil, 0600))
			}
			if tc == "missing tail" {
				require.NoError(t, os.Rename(last, last+".saved"))
			}
			if tc == "short tail" {
				require.NoError(t, os.WriteFile(last, b[:len(b)-1], 0600))
			}
			open := func() (database.DB, error) { return database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net) }
			for i := 0; i < 2; i++ {
				db, err := open()
				require.Nil(t, db)
				require.Error(t, err)
				if tc != "bad filename" {
					var dberr database.Error
					require.ErrorAs(t, err, &dberr)
					require.Equal(t, database.ErrCorruption, dberr.ErrorCode, "attempt %d", i)
				}
			}
			switch tc {
			case "bad filename":
				require.NoError(t, os.Rename(extra, extra+".ignored"))
			case "missing tail":
				require.NoError(t, os.Rename(last+".saved", last))
			case "short tail":
				require.NoError(t, os.WriteFile(last, b, 0600))
			}
			opened, err := open()
			require.NoError(t, err)
			f.db = opened.(*db)
			require.NoError(t, opened.View(func(tx database.Tx) error { f.checkView(t, tx, false); return nil }))
		})
	}
}

// A prune removes a prefix. A gap between retained files cannot be
// explained by either a normal prune or a partial rollover.
func TestFlatFileInteriorGap(t *testing.T) {
	for _, op := range []string{"open", "prune", "open-after-prune"} {
		t.Run(op, func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			if op == "open-after-prune" {
				require.NoError(t, f.db.Update(func(tx database.Tx) error {
					_, err := tx.PruneBlocks(4 * recoveryFileSize)
					return err
				}))
				f.checkFiles(t, 2)
			}
			if op != "prune" {
				require.NoError(t, f.db.Close())
				f.db = nil
			}
			middle := blockFilePath(f.path, 3)
			require.NoError(t, os.Rename(middle, middle+".saved"))
			if op == "prune" {
				err := f.prune(nil)
				require.True(t, database.IsCorruption(err), "incomplete store was pruned: %v", err)
			} else {
				opened, err := database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
				if opened != nil {
					require.NoError(t, opened.Close())
				}
				require.True(t, database.IsCorruption(err), "missing interior file accepted: %v", err)
			}
			require.NoError(t, os.Rename(middle+".saved", middle))
			if f.db == nil {
				opened, err := database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
				require.NoError(t, err)
				f.db = opened.(*db)
			}
			if op == "open-after-prune" {
				f.checkFiles(t, 2)
				require.NoError(t, f.db.View(func(tx database.Tx) error {
					for _, b := range f.blocks[2:] {
						_, err := tx.FetchBlock(b.Hash())
						require.NoError(t, err)
					}
					return nil
				}))
			} else {
				f.checkCurrent(t, false)
				f.checkFiles(t, 0)
			}
		})
	}
}

func TestFlatFilePrefixLoss(t *testing.T) {
	for _, mode := range []string{"full", "pruned", "legacy", "interrupted-tail"} {
		t.Run(mode, func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			var first uint32
			if mode == "legacy" || mode == "pruned" {
				require.NoError(t, f.prune(nil))
				first = recoveryPruned
				if mode == "legacy" {
					require.NoError(t, f.db.Update(func(tx database.Tx) error { return tx.Metadata().Delete(prunedKeyName) }))
				}
			}
			require.NoError(t, f.db.Close())
			f.db = nil
			missing := blockFilePath(f.path, first)
			require.NoError(t, os.Rename(missing, missing+".saved"))
			tail := blockFilePath(f.path, recoveryBlocks)
			if mode == "interrupted-tail" {
				require.NoError(t, os.WriteFile(tail, []byte("partial"), 0600))
			}
			opened, err := database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
			if opened != nil {
				require.NoError(t, opened.Close())
			}
			require.True(t, database.IsCorruption(err), "missing live prefix treated as pruned: %v", err)
			require.NoFileExists(t, missing)
			if mode == "interrupted-tail" {
				require.FileExists(t, tail)
			}
			require.NoError(t, os.Rename(missing+".saved", missing))
			opened, err = database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
			require.NoError(t, err)
			f.db = opened.(*db)
			f.checkCurrent(t, first > 0)
			require.NoFileExists(t, tail)
		})
	}
}

func TestFlatFileShortInterior(t *testing.T) {
	for _, mode := range []string{"open", "pruned", "rollback", "prune", "prune-retained"} {
		t.Run(mode, func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			fileNum := uint32(2)
			pruning := mode == "prune" || mode == "prune-retained"
			if mode == "pruned" {
				require.NoError(t, f.prune(nil))
				fileNum = recoveryPruned
			}
			if mode == "prune-retained" {
				fileNum = recoveryPruned
			}
			if !pruning {
				require.NoError(t, f.db.Close())
				f.db = nil
			}
			file := blockFilePath(f.path, fileNum)
			old, err := os.ReadFile(file)
			require.NoError(t, err)
			require.NoError(t, os.Truncate(file, int64(len(old)-1)))
			extra := blockFilePath(f.path, recoveryBlocks)
			if mode == "rollback" {
				require.NoError(t, os.WriteFile(extra, []byte("partial"), 0600))
			}
			if pruning {
				err = f.prune(nil)
			} else {
				var opened database.DB
				opened, err = database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
				if opened != nil {
					require.NoError(t, opened.Close())
				}
			}
			require.True(t, database.IsCorruption(err), "accepted short block file: %v", err)
			if mode == "rollback" {
				require.FileExists(t, extra)
			}
			require.NoError(t, os.WriteFile(file, old, 0600))
			if pruning {
				f.checkCurrent(t, false)
				require.NoError(t, f.prune(nil))
				f.reopen(t)
			} else {
				opened, err := database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
				require.NoError(t, err)
				f.db = opened.(*db)
			}
			f.checkCurrent(t, pruning || mode == "pruned")
			require.NoFileExists(t, extra)
		})
	}
}
