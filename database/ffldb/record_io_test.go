// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

type partialRecord struct {
	filer
	at int
}

type diskFullFile struct{ filer }

func (f diskFullFile) WriteAt(data []byte, offset int64) (int, error) {
	n, err := f.filer.WriteAt(data[:1], offset)
	if err != nil {
		return n, err
	}
	return n, syscall.ENOSPC
}

func TestDiskFullRollback(t *testing.T) {
	for _, mode := range []string{"write", "sync"} {
		t.Run(mode, func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			f.db.cache.maxSize = 0
			store := f.db.store
			open := store.openWriteFileFunc
			store.openWriteFileFunc = func(n, minimum uint32) (filer, error) {
				file, err := open(n, minimum)
				if err != nil || n != recoveryBlocks {
					return file, err
				}
				if mode == "sync" {
					return recoveryFileError{file, "sync", syscall.ENOSPC}, nil
				}
				return diskFullFile{file}, nil
			}
			msg := chaincfg.ObtcRegTestParams.GenesisBlock.Copy()
			msg.Header.Nonce = recoveryBlocks
			extra := btcutil.NewBlock(msg)
			write := func(tx database.Tx) error {
				if err := tx.Metadata().Put([]byte("checkpoint"), []byte("after")); err != nil {
					return err
				}
				return tx.StoreBlock(extra)
			}
			err := f.db.Update(write)
			store.openWriteFileFunc = open
			require.ErrorIs(t, err, syscall.ENOSPC)
			require.NoFileExists(t, blockFilePath(f.path, recoveryBlocks))
			f.checkCurrent(t, false)
			f.reopen(t)
			f.checkCurrent(t, false)
			require.NoError(t, f.db.Update(write))
			f.reopen(t)
			require.NoError(t, f.db.View(func(tx database.Tx) error {
				require.Equal(t, []byte("after"), tx.Metadata().Get([]byte("checkpoint")))
				raw, err := tx.FetchBlock(extra.Hash())
				require.NoError(t, err)
				want, err := extra.Bytes()
				require.NoError(t, err)
				require.Equal(t, want, raw)
				return nil
			}))
		})
	}
}

func (f *partialRecord) WriteAt(data []byte, offset int64) (int, error) {
	f.at--
	if f.at == 0 {
		data = data[:len(data)-1]
	}
	return f.filer.WriteAt(data, offset)
}

func TestFlatFileShortWrite(t *testing.T) {
	for i, phase := range []string{"network", "length", "payload", "checksum"} {
		t.Run(phase, func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			store := f.db.store
			open := store.openWriteFileFunc
			store.openWriteFileFunc = func(n, minimum uint32) (filer, error) {
				file, err := open(n, minimum)
				if err != nil {
					return nil, err
				}
				if n == recoveryBlocks {
					return &partialRecord{file, i + 1}, nil
				}
				return file, nil
			}
			msg := chaincfg.ObtcRegTestParams.GenesisBlock.Copy()
			msg.Header.Nonce = recoveryBlocks
			extra := btcutil.NewBlock(msg)
			err := f.db.Update(func(tx database.Tx) error { return tx.StoreBlock(extra) })
			store.openWriteFileFunc = open
			require.ErrorIs(t, err, io.ErrShortWrite)
			require.NoFileExists(t, blockFilePath(f.path, recoveryBlocks))
			f.checkCurrent(t, false)
			f.reopen(t)
			f.checkCurrent(t, false)
			require.NoError(t, f.db.Update(func(tx database.Tx) error { return tx.StoreBlock(extra) }))
			f.reopen(t)
			require.NoError(t, f.db.View(func(tx database.Tx) error {
				raw, err := tx.FetchBlock(extra.Hash())
				require.NoError(t, err)
				want, err := extra.Bytes()
				require.NoError(t, err)
				require.Equal(t, want, raw)
				return nil
			}))
		})
	}
}

func TestFlatFileRollover(t *testing.T) {
	for _, scenario := range []string{"last number", "close"} {
		t.Run(scenario, func(t *testing.T) {
			path := t.TempDir()
			store, _, err := newBlockStore(path, chaincfg.ObtcRegTestParams.Net)
			require.NoError(t, err)
			wc := store.writeCursor
			wc.curOffset = store.maxBlockFileSize
			failure := errors.New("close before rollover")
			if scenario == "last number" {
				wc.curFileNum = math.MaxUint32
			} else {
				wc.curFile.file = recoveryFileError{&mockFile{maxSize: -1}, "close", failure}
			}
			previous := wc.curFileNum
			_, err = store.writeBlock([]byte{1})
			if wc.curFile.file != nil {
				_ = wc.curFile.file.Close()
			}
			require.Error(t, err)
			if scenario == "close" {
				require.ErrorIs(t, err, failure)
			}
			require.Equal(t, previous, wc.curFileNum)
			require.Equal(t, store.maxBlockFileSize, wc.curOffset)
			require.NoFileExists(t, blockFilePath(path, previous+1))
		})
	}
}

func TestFlatFileCloseErrors(t *testing.T) {
	for _, scenario := range []string{"handles", "handles and flush", "handles and flush and metadata"} {
		t.Run(scenario, func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			handle := f.db
			f.db = nil
			write := errors.New("writer close")
			pending := []error{write}
			syncFail := scenario != "handles"
			if syncFail {
				pending = append(pending, errSyncFail)
			}
			if scenario == "handles and flush and metadata" {
				require.NoError(t, handle.cache.ldb.Close())
				pending = append(pending, leveldb.ErrClosed)
			}
			writer := &mockFile{maxSize: -1, forceSyncErr: syncFail}
			handle.store.writeCursor.curFile.file = recoveryFileError{writer, "close", write}
			var readers []*mockFile
			for i := range 2 {
				fail := fmt.Errorf("reader %d close", i)
				pending = append(pending, fail)
				reader := &mockFile{maxSize: -1}
				readers = append(readers, reader)
				handle.store.openBlockFiles[uint32(i)] = &lockableFile{file: recoveryFileError{reader, "close", fail}}
			}
			err := handle.Close()
			require.True(t, writer.closed)
			for _, reader := range readers {
				require.True(t, reader.closed)
			}
			for _, failure := range pending {
				require.ErrorIs(t, err, failure)
			}
			var problem database.Error
			require.ErrorAs(t, handle.Close(), &problem)
			require.Equal(t, database.ErrDbNotOpen, problem.ErrorCode)
			reopened, err := database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
			require.NoError(t, err)
			f.db = reopened.(*db)
			f.checkCurrent(t, false)
		})
	}
}

func TestIndexedFileLoss(t *testing.T) {
	for _, mode := range []string{"missing", "short", "temporary"} {
		t.Run(mode, func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			path := blockFilePath(f.path, 2)
			open := f.db.store.openFileFunc
			temporary := errors.New("temporary read interruption")
			if mode == "temporary" {
				f.db.store.openFileFunc = func(n uint32) (*lockableFile, error) {
					if n == 2 {
						return nil, temporary
					}
					return open(n)
				}
			} else {
				require.NoError(t, os.Rename(path, path+".saved"))
				if mode == "short" {
					require.NoError(t, os.WriteFile(path, []byte("short"), 0600))
				}
			}
			require.NoError(t, f.db.View(func(tx database.Tx) error {
				hash := f.blocks[2].Hash()
				hashes := []chainhash.Hash{*f.blocks[4].Hash(), *hash, *f.blocks[0].Hash()}
				check := func(err error) {
					t.Helper()
					if mode == "temporary" {
						require.ErrorIs(t, err, temporary)
						require.False(t, database.IsStorageUnavailable(err))
						return
					}
					require.True(t, database.IsCorruption(err), "%v", err)
					if mode == "missing" {
						require.ErrorIs(t, err, os.ErrNotExist)
					} else {
						require.ErrorIs(t, err, io.EOF)
					}
				}
				single, err := tx.FetchBlock(hash)
				check(err)
				require.Nil(t, single)
				batch, err := tx.FetchBlocks(hashes)
				check(err)
				require.Nil(t, batch)
				single, err = tx.FetchBlockHeader(hash)
				check(err)
				require.Nil(t, single)
				batch, err = tx.FetchBlockHeaders(hashes)
				check(err)
				require.Nil(t, batch)
				return nil
			}))
			f.db.store.openFileFunc = open
			if mode != "temporary" {
				require.NoError(t, f.db.Close())
				f.db = nil
				if mode == "short" {
					require.NoError(t, os.Rename(path, path+".short"))
				}
				require.NoError(t, os.Rename(path+".saved", path))
				opened, err := database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
				require.NoError(t, err)
				f.db = opened.(*db)
			}
			f.checkCurrent(t, false)
		})
	}
}

type recordReadResult struct {
	filer
	short bool
	err   error
}

func (f recordReadResult) ReadAt(buf []byte, off int64) (int, error) {
	if f.short {
		buf = buf[:len(buf)-1]
	}
	n, err := f.filer.ReadAt(buf, off)
	if err != nil {
		return n, err
	}
	return n, f.err
}

func TestFlatFileReaderBoundary(t *testing.T) {
	f := newPruneRecoveryFixture(t)
	block := f.blocks[recoveryBlocks-1]
	wc := f.db.store.writeCursor
	file, err := f.db.store.openWriteFileFunc(wc.curFileNum, wc.curOffset)
	require.NoError(t, err)
	wc.curFile.file = file
	raw, err := block.Bytes()
	require.NoError(t, err)
	temporary := errors.New("temporary read failure")
	for _, tc := range []struct {
		name          string
		short         bool
		readErr, want error
	}{
		{"complete-with-EOF", false, io.EOF, nil},
		{"incomplete", true, nil, io.ErrUnexpectedEOF},
		{"incomplete-with-EOF", true, io.EOF, io.EOF},
		{"other-error", false, temporary, temporary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wc.curFile.file = recordReadResult{file, tc.short, tc.readErr}
			require.NoError(t, f.db.View(func(tx database.Tx) error {
				blockData, err := tx.FetchBlock(block.Hash())
				require.ErrorIs(t, err, tc.want)
				header, err := tx.FetchBlockHeader(block.Hash())
				require.ErrorIs(t, err, tc.want)
				if tc.want == nil {
					require.Equal(t, raw, blockData)
					require.Equal(t, raw[:blockHdrSize], header)
				} else {
					require.Nil(t, blockData)
					require.Nil(t, header)
					require.Equal(t, tc.short, database.IsCorruption(err))
				}
				return nil
			}))
		})
	}
	wc.curFile.file = file
	f.checkCurrent(t, false)
}

func TestFlatFileFirstAppend(t *testing.T) {
	for _, mode := range []string{"missing", "short", "missing-rollover", "short-rollover"} {
		t.Run(mode, func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			file := blockFilePath(f.path, recoveryBlocks-1)
			require.NoError(t, os.Rename(file, file+".saved"))
			short := mode == "short" || mode == "short-rollover"
			if short {
				require.NoError(t, os.WriteFile(file, []byte("short"), 0600))
			}
			if mode == "missing" || mode == "short" {
				f.db.store.maxBlockFileSize = maxBlockFileSize
			}
			msg := chaincfg.ObtcRegTestParams.GenesisBlock.Copy()
			msg.Header.Nonce = recoveryBlocks
			extra := btcutil.NewBlock(msg)
			write := func(tx database.Tx) error {
				if err := tx.Metadata().Put([]byte("checkpoint"), []byte("next")); err != nil {
					return err
				}
				return tx.StoreBlock(extra)
			}
			err := f.db.Update(write)
			require.True(t, database.IsCorruption(err), "accepted append at lost cursor: %v", err)
			require.NoFileExists(t, blockFilePath(f.path, recoveryBlocks))
			if short {
				contents, err := os.ReadFile(file)
				require.NoError(t, err)
				require.Equal(t, []byte("short"), contents)
				require.NoError(t, os.Rename(file, file+".short"))
			} else {
				require.NoFileExists(t, file)
			}
			require.NoError(t, os.Rename(file+".saved", file))
			f.checkCurrent(t, false)
			require.NoError(t, f.db.Update(write))
			f.reopen(t)
			require.NoError(t, f.db.View(func(tx database.Tx) error {
				require.Equal(t, []byte("next"), tx.Metadata().Get([]byte("checkpoint")))
				for _, b := range []*btcutil.Block{f.blocks[recoveryBlocks-1], extra} {
					want, err := b.Bytes()
					require.NoError(t, err)
					got, err := tx.FetchBlock(b.Hash())
					require.NoError(t, err)
					require.Equal(t, want, got)
				}
				return nil
			}))
		})
	}
}

func TestFlatFileActiveWriter(t *testing.T) {
	for _, mode := range []string{"append", "rollover", "flush", "replace"} {
		t.Run(mode, func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			f.db.store.maxBlockFileSize = maxBlockFileSize
			insert := func(n uint32) error {
				msg := chaincfg.ObtcRegTestParams.GenesisBlock.Copy()
				msg.Header.Nonce = n
				return f.db.Update(func(tx database.Tx) error { return tx.StoreBlock(btcutil.NewBlock(msg)) })
			}
			require.NoError(t, insert(recoveryBlocks))
			wc := f.db.store.writeCursor
			require.NotNil(t, wc.curFile.file)
			fileNum, end := wc.curFileNum, wc.curOffset
			file := blockFilePath(f.path, fileNum)
			old, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Len(t, old, int(end))
			if mode == "rollover" {
				f.db.store.maxBlockFileSize = end
			}
			active := wc.curFile.file
			if mode == "replace" {
				// Model an open handle to an older copy without relying
				// on whether the host permits renaming an open file.
				other, err := os.Create(file + ".saved")
				require.NoError(t, err)
				_, err = other.Write(old)
				require.NoError(t, err)
				wc.curFile.file = other
			} else {
				require.NoError(t, os.Truncate(file, int64(end)-1))
			}
			if mode == "flush" {
				err = f.db.cache.flush()
			} else {
				err = insert(recoveryBlocks + 1)
			}
			if mode == "replace" {
				require.NoError(t, wc.curFile.file.Close())
				wc.curFile.file = active
			} else {
				require.NoError(t, os.WriteFile(file, old, 0600))
			}
			require.True(t, database.IsCorruption(err), "accepted changed active file: %v", err)
			require.Equal(t, fileNum, wc.curFileNum)
			require.Equal(t, end, wc.curOffset)
			require.NoFileExists(t, blockFilePath(f.path, fileNum+1))
			require.NoError(t, insert(recoveryBlocks+1))
			f.reopen(t)
			f.checkCurrent(t, false)
			for _, n := range []uint32{recoveryBlocks, recoveryBlocks + 1} {
				msg := chaincfg.ObtcRegTestParams.GenesisBlock.Copy()
				msg.Header.Nonce = n
				b := btcutil.NewBlock(msg)
				want, err := b.Bytes()
				require.NoError(t, err)
				require.NoError(t, f.db.View(func(tx database.Tx) error {
					got, err := tx.FetchBlock(b.Hash())
					require.NoError(t, err)
					require.Equal(t, want, got)
					return nil
				}))
			}
		})
	}
}

// A failed write may leave fewer bytes than the logical write cursor.
// Losing uncommitted bytes is harmless. Truncate must never extend an
// already short committed prefix and make later recovery appear safe.
func TestFlatFileRollbackPrefix(t *testing.T) {
	for _, delta := range []int64{-1, 0, 1} {
		t.Run(fmt.Sprintf("offset%+d", delta), func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			store := f.db.store
			store.maxBlockFileSize = maxBlockFileSize
			wc := store.writeCursor
			n, start := wc.curFileNum, wc.curOffset
			path := blockFilePath(f.path, n)
			saved, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Len(t, saved, int(start))
			raw, err := f.blocks[0].Bytes()
			require.NoError(t, err)
			_, err = store.writeBlock(raw)
			require.NoError(t, err)
			require.Greater(t, wc.curOffset, start)
			require.NoError(t, os.Truncate(path, int64(start)+delta))
			rollbackErr := store.handleRollback(n, start)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			if delta < 0 {
				require.NoError(t, os.WriteFile(path, saved, 0600))
				require.True(t, database.IsCorruption(rollbackErr), "rollback returned %v", rollbackErr)
				require.Equal(t, saved[:start-1], data)
			} else {
				require.NoError(t, rollbackErr)
				require.Equal(t, saved, data)
			}
			require.Equal(t, start, wc.curOffset)
			require.Equal(t, n, wc.curFileNum)
			f.reopen(t)
			f.checkCurrent(t, false)
		})
	}
}

// A read descriptor can outlive an incomplete file. Once the full file
// is back, retrying in the same database must open the restored path.
func TestFlatFileReaderReopen(t *testing.T) {
	for _, mode := range []string{"block", "header", "batch", "region", "different block", "different header"} {
		t.Run(mode, func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			store := f.db.store
			const num = 2
			path := blockFilePath(f.path, num)
			require.NoError(t, os.Rename(path, path+".saved"))
			different := mode == "different block" || mode == "different header"
			content := []byte("partial")
			if different {
				// An archive can also contain a complete file from
				// a different point in the retained block sequence.
				var err error
				content, err = os.ReadFile(blockFilePath(f.path, num-1))
				require.NoError(t, err)
			}
			require.NoError(t, os.WriteFile(path, content, 0600))
			block := f.blocks[num]
			raw, err := block.Bytes()
			require.NoError(t, err)
			read := func() ([]byte, error) {
				tx, err := f.db.Begin(false)
				require.NoError(t, err)
				defer tx.Rollback()
				switch mode {
				case "header", "different header":
					return tx.FetchBlockHeader(block.Hash())
				case "batch":
					data, err := tx.FetchBlocks([]chainhash.Hash{*f.blocks[1].Hash(), *block.Hash()})
					if err != nil {
						require.Nil(t, data)
						return nil, err
					}
					return data[1], nil
				case "region":
					return tx.FetchBlockRegion(&database.BlockRegion{Hash: block.Hash(), Offset: 2, Len: 8})
				default:
					return tx.FetchBlock(block.Hash())
				}
			}
			data, err := read()
			if different {
				require.ErrorContains(t, err, "stored block header does not match")
			} else {
				require.ErrorIs(t, err, io.EOF)
			}
			require.True(t, database.IsCorruption(err))
			require.Nil(t, data)
			require.NoError(t, os.Rename(path, path+".partial"))
			require.NoError(t, os.Rename(path+".saved", path))

			data, err = read()
			require.NoError(t, err)
			switch mode {
			case "header", "different header":
				raw = raw[:blockHdrSize]
			case "region":
				raw = raw[2:10]
			}
			require.Equal(t, raw, data)
			require.Equal(t, len(store.openBlockFiles), store.openBlocksLRU.Len())
			require.Equal(t, len(store.openBlockFiles), len(store.fileNumToLRUElem))
			f.checkCurrent(t, false)
			require.NoError(t, f.prune(nil))
			f.checkCurrent(t, true)
			f.checkFiles(t, recoveryPruned)
		})
	}
}

type pausedRecordReader struct {
	filer
	entered chan<- struct{}
	resume  <-chan struct{}
	err     error
}

func (r pausedRecordReader) ReadAt([]byte, int64) (int, error) {
	r.entered <- struct{}{}
	<-r.resume
	return 0, r.err
}

// Two failed reads can both try to release a cached file. They must
// let each other finish, even if a prune commits while they are reading.
func TestFlatFileReaderHandoff(t *testing.T) {
	for _, prune := range []bool{false, true} {
		t.Run(fmt.Sprintf("prune=%t", prune), func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			store := f.db.store
			const num = 2
			reader, err := store.blockFile(num)
			require.NoError(t, err)
			reader.RUnlock()
			entered := make(chan struct{}, 2)
			resume := make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			temporary := errors.New("temporary read interruption")
			reader.file = pausedRecordReader{reader.file, entered, resume, temporary}

			done := make(chan error, 2)
			for range 2 {
				go func() {
					done <- f.db.View(func(tx database.Tx) error {
						_, err := tx.FetchBlock(f.blocks[num].Hash())
						return err
					})
				}()
			}
			for range 2 {
				select {
				case <-entered:
				case <-time.After(10 * time.Second):
					t.Fatal("waiting for concurrent reads")
				}
			}
			if prune {
				committed := make(chan error, 1)
				go func() { committed <- f.prune(nil) }()
				select {
				case err := <-committed:
					require.NoError(t, err)
				case <-time.After(10 * time.Second):
					t.Fatal("pruning blocked on active reads")
				}
				f.checkFiles(t, 0)
			}
			release()
			for range 2 {
				select {
				case err := <-done:
					require.ErrorIs(t, err, temporary)
				case <-time.After(10 * time.Second):
					t.Fatal("failed readers did not finish")
				}
			}
			require.NotContains(t, store.openBlockFiles, uint32(num))
			require.Zero(t, store.openBlocksLRU.Len())
			require.Empty(t, store.fileNumToLRUElem)
			if prune {
				f.checkFiles(t, recoveryPruned)
			} else {
				// A delayed failure on the old handle must not evict
				// the replacement that another retry has opened.
				replacement, err := store.blockFile(num)
				require.NoError(t, err)
				replacement.RUnlock()
				store.discardReader(num, reader)
				require.Same(t, replacement, store.openBlockFiles[uint32(num)])
			}
			f.checkCurrent(t, prune)
		})
	}
}
