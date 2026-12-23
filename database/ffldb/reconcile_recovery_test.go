// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestWriteCursorEncoding(t *testing.T) {
	for _, pos := range [][2]uint32{{0, 0}, {1, 72}, {math.MaxUint32, math.MaxUint32}} {
		row := serializeWriteRow(pos[0], pos[1])
		file, offset, err := deserializeWriteRow(row)
		require.NoError(t, err)
		require.Equal(t, pos, [2]uint32{file, offset})
		for i := range row {
			corrupt := append([]byte(nil), row...)
			corrupt[i] ^= 1
			_, _, err := deserializeWriteRow(corrupt)
			var problem database.Error
			require.ErrorAs(t, err, &problem)
			require.Equal(t, database.ErrCorruption, problem.ErrorCode)
		}
	}
	valid := serializeWriteRow(1, 72)
	for n := 0; n <= len(valid)+1; n++ {
		if n == len(valid) {
			continue
		}
		t.Run(fmt.Sprintf("length %d", n), func(t *testing.T) {
			raw := make([]byte, n)
			copy(raw, valid)
			_, _, err := deserializeWriteRow(raw)
			var problem database.Error
			require.ErrorAs(t, err, &problem)
			require.Equal(t, database.ErrCorruption, problem.ErrorCode)
		})
	}
}

func restoreCursor(t *testing.T, dir string, data []byte) {
	t.Helper()
	ldb, err := leveldb.OpenFile(filepath.Join(dir, metadataDbName), nil)
	require.NoError(t, err)
	key := bucketizedKey(metadataBucketID, writeLocKeyName)
	if data == nil {
		err = ldb.Delete(key, nil)
	} else {
		err = ldb.Put(key, data, nil)
	}
	require.NoError(t, err)
	require.NoError(t, ldb.Close())
}

func TestWriteCursorOpenRepair(t *testing.T) {
	f := newPruneRecoveryFixture(t)
	wc := f.db.store.writeCursor
	row := serializeWriteRow(wc.curFileNum, wc.curOffset)
	require.NoError(t, f.db.Close())
	f.db = nil
	for _, raw := range [][]byte{nil, {}, row[:4], row[:11], append(append([]byte{}, row...), 1), make([]byte, 12)} {
		restoreCursor(t, f.path, raw)
		opened, err := database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
		require.Nil(t, opened)
		var problem database.Error
		require.ErrorAs(t, err, &problem)
		require.Equal(t, database.ErrCorruption, problem.ErrorCode)
		f.checkFiles(t, 0)
	}
	restoreCursor(t, f.path, row)
	opened, err := database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
	require.NoError(t, err)
	f.db = opened.(*db)
	f.checkCurrent(t, false)
}

func TestReconcileTail(t *testing.T) {
	for _, scenario := range []string{"same file", "multiple", "missing base", "short base", "gap"} {
		t.Run(scenario, func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			n := f.db.store.writeCursor.curFileNum
			require.NoError(t, f.db.Close())
			f.db = nil
			target := blockFilePath(f.path, n)
			original, err := os.ReadFile(target)
			require.NoError(t, err)
			uncommitted := []byte("uncommitted")
			first, second := blockFilePath(f.path, n+1), blockFilePath(f.path, n+2)
			switch scenario {
			case "short base":
				require.NoError(t, os.WriteFile(target, original[:len(original)-2], 0600))
			case "missing base":
				require.NoError(t, os.Rename(target, target+".saved"))
			default:
				require.NoError(t, os.WriteFile(target, append(append([]byte{}, original...), uncommitted...), 0600))
			}
			if scenario != "same file" {
				if scenario != "gap" {
					require.NoError(t, os.WriteFile(first, uncommitted, 0600))
				}
				require.NoError(t, os.WriteFile(second, uncommitted, 0600))
			}
			opened, err := database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
			if scenario == "short base" || scenario == "missing base" || scenario == "gap" {
				if opened != nil {
					require.NoError(t, opened.Close())
					t.Error("accepted a discontinuous tail")
				}
				if err != nil {
					var problem database.Error
					require.ErrorAs(t, err, &problem)
					require.Equal(t, database.ErrCorruption, problem.ErrorCode)
				}
				data, readErr := os.ReadFile(second)
				require.NoError(t, readErr)
				require.Equal(t, uncommitted, data)
				if scenario == "missing base" {
					require.NoFileExists(t, target)
				}
				if scenario == "short base" {
					got, err := os.ReadFile(target)
					require.NoError(t, err)
					require.Equal(t, original[:len(original)-2], got)
				}
				return
			}
			require.NoError(t, err)
			f.db = opened.(*db)
			f.checkCurrent(t, false)
			data, err := os.ReadFile(target)
			require.NoError(t, err)
			require.Equal(t, original, data)
			require.NoFileExists(t, first)
			require.NoFileExists(t, second)
			f.reopen(t)
			f.checkCurrent(t, false)
		})
	}
}

type recoveryFileError struct {
	filer
	op      string
	failure error
}

func (f recoveryFileError) Close() error {
	err := f.filer.Close()
	if f.op == "close" {
		return errors.Join(f.failure, err)
	}
	return err
}
func (f recoveryFileError) Sync() error {
	if f.op == "sync" {
		return f.failure
	}
	return f.filer.Sync()
}
func (f recoveryFileError) Truncate(n int64) error {
	if f.op == "truncate" {
		return f.failure
	}
	return f.filer.Truncate(n)
}

func TestReconcileIOErrors(t *testing.T) {
	for _, op := range []string{"open", "close", "delete", "truncate", "sync"} {
		t.Run(op, func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			store := f.db.store
			wc := store.writeCursor
			original := wc.curOffset
			require.Nil(t, wc.curFile.file)
			injected := errors.New("injected " + op)
			open := store.openWriteFileFunc
			store.openWriteFileFunc = func(n, minimum uint32) (filer, error) {
				if op == "open" {
					return nil, injected
				}
				file, err := open(n, minimum)
				if err != nil {
					return nil, err
				}
				return recoveryFileError{file, op, injected}, nil
			}
			if op == "delete" || op == "close" {
				wc.curFileNum++
				require.NoError(t, os.WriteFile(blockFilePath(f.path, wc.curFileNum), []byte("tail"), 0600))
				if op == "close" {
					file, err := store.openWriteFileFunc(wc.curFileNum, 0)
					require.NoError(t, err)
					wc.curFile.file = file
				} else {
					store.deleteFileFunc = func(uint32) error { return injected }
				}
			} else {
				wc.curOffset++
			}
			opened, err := reconcileDB(f.db, false)
			if wc.curFile.file != nil {
				require.NoError(t, wc.curFile.file.Close())
				wc.curFile.file = nil
			}
			if opened != nil {
				t.Error("recovery reported success despite " + op + " failure")
			}
			require.ErrorIs(t, err, injected)
			require.Equal(t, original, wc.curOffset)
			f.reopen(t)
			f.checkCurrent(t, false)
		})
	}
}

func TestReconcileCommitErrors(t *testing.T) {
	f := newPruneRecoveryFixture(t)
	store := f.db.store
	open, remove := store.openWriteFileFunc, store.deleteFileFunc
	writeFailure := errors.New("open for write")
	cleanupFailure := errors.New("clean up after write")
	store.openWriteFileFunc = func(n, minimum uint32) (filer, error) {
		if n == recoveryBlocks {
			return nil, writeFailure
		}
		return open(n, minimum)
	}
	store.deleteFileFunc = func(uint32) error { return cleanupFailure }
	msg := chaincfg.ObtcRegTestParams.GenesisBlock.Copy()
	msg.Header.Nonce = recoveryBlocks
	extra := btcutil.NewBlock(msg)
	err := f.prune(extra)
	store.openWriteFileFunc, store.deleteFileFunc = open, remove
	require.ErrorIs(t, err, writeFailure)
	require.ErrorIs(t, err, cleanupFailure)
	var failure database.Error
	require.ErrorAs(t, err, &failure)
	require.Equal(t, database.ErrDriverSpecific, failure.ErrorCode)
	f.checkFiles(t, 0)
	f.checkCurrent(t, false)
	f.reopen(t)
	f.checkCurrent(t, false)
	require.NoError(t, f.db.Update(func(tx database.Tx) error { return tx.StoreBlock(extra) }))
	f.reopen(t)
	require.NoError(t, f.db.View(func(tx database.Tx) error {
		got, err := tx.FetchBlock(extra.Hash())
		require.NoError(t, err)
		bytes, err := extra.Bytes()
		require.NoError(t, err)
		require.Equal(t, bytes, got)
		return nil
	}))
}

// A cursor from an older backup can be well formed but disagree with
// current block locations. None of the live files is a disposable tail.
func TestReconcileCursorBehindIndex(t *testing.T) {
	for _, mode := range []string{"offset", "file", "origin", "pruned"} {
		t.Run(mode, func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			if mode == "pruned" {
				require.NoError(t, f.prune(nil))
			}
			wc := f.db.store.writeCursor
			last, end := wc.curFileNum, wc.curOffset
			require.NoError(t, f.db.Close())
			f.db = nil
			file := blockFilePath(f.path, last)
			original, err := os.ReadFile(file)
			require.NoError(t, err)
			set := func(n, pos uint32) { t.Helper(); restoreCursor(t, f.path, serializeWriteRow(n, pos)) }
			switch mode {
			case "offset":
				set(last, end-1)
			case "origin":
				set(0, 0)
			default:
				size, err := blockFileSize(f.path, last-1)
				require.NoError(t, err)
				set(last-1, size)
			}
			opened, err := database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
			if opened != nil {
				require.NoError(t, opened.Close())
			}
			require.True(t, database.IsCorruption(err), "accepted stale write cursor: %v", err)
			data, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, original, data)
			set(last, end)
			opened, err = database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
			require.NoError(t, err)
			f.db = opened.(*db)
			f.checkCurrent(t, mode == "pruned")
		})
	}
}

func TestReconcileSingleFileRestore(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	dir := t.TempDir()
	store, err := database.Create(dbType, dir, params.Net)
	require.NoError(t, err)
	file := blockFilePath(dir, 0)
	var ends []uint32
	var blocks []*btcutil.Block
	for i := range 2 {
		msg := params.GenesisBlock.Copy()
		msg.Header.Nonce = uint32(i)
		block := btcutil.NewBlock(msg)
		require.NoError(t, store.Update(func(tx database.Tx) error { return tx.StoreBlock(block) }))
		size, err := blockFileSize(dir, 0)
		require.NoError(t, err)
		ends = append(ends, size)
		blocks = append(blocks, block)
	}
	require.NoError(t, store.Close())
	data, err := os.ReadFile(file)
	require.NoError(t, err)

	// The block file and cursor match each other. A newer location
	// index still references another record that was never restored.
	restoreCursor(t, dir, serializeWriteRow(0, ends[0]))
	require.NoError(t, os.Truncate(file, int64(ends[0])))
	store, err = database.Open(dbType, dir, params.Net)
	if store != nil {
		require.NoError(t, store.Close())
	}
	require.True(t, database.IsCorruption(err), "accepted incomplete single-file restore: %v", err)
	require.NoError(t, os.WriteFile(file, data, 0600))
	restoreCursor(t, dir, serializeWriteRow(0, ends[1]))
	store, err = database.Open(dbType, dir, params.Net)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	require.NoError(t, store.View(func(tx database.Tx) error {
		for _, block := range blocks {
			want, err := block.Bytes()
			require.NoError(t, err)
			actual, err := tx.FetchBlock(block.Hash())
			require.NoError(t, err)
			require.Equal(t, want, actual)
		}
		return nil
	}))
}

// A location with an incomplete key cannot be read back by block
// hash. Verify the same index invariant on recovery and pruning before
// removing any uncommitted bytes.
func TestReconcileLocationKey(t *testing.T) {
	for _, size := range []int{chainhash.HashSize - 1, chainhash.HashSize, chainhash.HashSize + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			hash := f.blocks[0].Hash()
			key := append(hash[:], byte(0))[:size]
			require.NoError(t, f.db.Update(func(tx database.Tx) error {
				idx := tx.(*transaction).blockIdxBucket
				loc := append([]byte(nil), idx.Get(hash[:])...)
				require.Len(t, loc, blockLocSize)
				if err := idx.Delete(hash[:]); err != nil {
					return err
				}
				// Old records may have extra bytes after the location.
				return idx.Put(key, append(loc, make([]byte, wire.MaxBlockHeaderPayload)...))
			}))
			n := f.db.store.writeCursor.curFileNum
			require.NoError(t, f.db.Close())
			f.db = nil
			tail := blockFilePath(f.path, n+1)
			require.NoError(t, os.WriteFile(tail, []byte("uncommitted"), 0600))
			opened, err := database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
			if opened != nil {
				f.db = opened.(*db)
			}
			if size == chainhash.HashSize {
				require.NoError(t, err)
				require.NoFileExists(t, tail)
				f.checkCurrent(t, false)
				return
			}
			require.True(t, database.IsCorruption(err), "reopened incomplete block index: %v", err)
			require.Nil(t, opened)
			data, err := os.ReadFile(tail)
			require.NoError(t, err)
			require.Equal(t, "uncommitted", string(data))
		})
	}
}
