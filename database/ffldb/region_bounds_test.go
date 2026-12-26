// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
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
)

func requireRegionError(t *testing.T, err error, want database.ErrorCode) {
	t.Helper()
	var dbErr database.Error
	require.ErrorAs(t, err, &dbErr)
	require.Equal(t, want, dbErr.ErrorCode)
}

// A region is relative to the serialized message. Its boundaries must be
// identical while the block is pending, after commit and after reopen.
func TestBlockRegionBoundaries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ffldb")
	params := &chaincfg.RegressionNetParams
	db, err := database.Create("ffldb", path, params.Net)
	require.NoError(t, err)
	defer func() {
		if db != nil {
			require.NoError(t, db.Close())
		}
	}()
	first := btcutil.NewBlock(params.GenesisBlock)
	raw, err := first.Bytes()
	require.NoError(t, err)
	length := uint32(len(raw))
	next := *params.GenesisBlock
	next.Header.PrevBlock = *first.Hash()
	next.Header.Nonce++
	second := btcutil.NewBlock(&next)
	other, err := second.Bytes()
	require.NoError(t, err)
	check := func(t *testing.T, tx database.Tx) {
		t.Helper()
		header := database.BlockRegion{Hash: first.Hash(), Len: wire.MaxBlockHeaderPayload}
		tail := database.BlockRegion{Hash: second.Hash(), Offset: length - 1, Len: 1}
		for _, tc := range []struct {
			name         string
			offset, size uint32
			valid        bool
		}{
			{"empty start", 0, 0, true},
			{"whole", 0, length, true},
			{"last byte", length - 1, 1, true},
			{"empty end", length, 0, true},
			{"one too many", 0, length + 1, false},
			{"cross end", length - 1, 2, false},
			{"first past end", length, 1, false},
			{"empty past end", length + 1, 0, false},
			{"wrap", math.MaxUint32, 2, false},
			{"wrap length", 1, math.MaxUint32, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := database.BlockRegion{Hash: first.Hash(), Offset: tc.offset, Len: tc.size}
				got, err := tx.FetchBlockRegion(&r)
				many, batchErr := tx.FetchBlockRegions([]database.BlockRegion{tail, r, header, r})
				if !tc.valid {
					requireRegionError(t, err, database.ErrBlockRegionInvalid)
					require.Nil(t, got)
					requireRegionError(t, batchErr, database.ErrBlockRegionInvalid)
					require.Nil(t, many)
					return
				}
				require.NoError(t, err)
				require.NoError(t, batchErr)
				want := raw[tc.offset : tc.offset+tc.size]
				require.Equal(t, want, got)
				require.Equal(t, [][]byte{other[length-1:], want, raw[:header.Len], want}, many)
			})
		}
		for extra := uint32(1); extra <= 12; extra++ {
			t.Run(fmt.Sprintf("second end plus %d", extra), func(t *testing.T) {
				past := database.BlockRegion{Hash: second.Hash(), Offset: length, Len: extra}
				_, err := tx.FetchBlockRegion(&past)
				requireRegionError(t, err, database.ErrBlockRegionInvalid)
				_, err = tx.FetchBlockRegions([]database.BlockRegion{header, past})
				requireRegionError(t, err, database.ErrBlockRegionInvalid)
			})
		}
		headers, err := tx.FetchBlockHeaders([]chainhash.Hash{*second.Hash(), *first.Hash()})
		require.NoError(t, err)
		require.Equal(t, [][]byte{other[:header.Len], raw[:header.Len]}, headers)
		_, err = tx.FetchBlockRegion(&database.BlockRegion{Hash: &chainhash.Hash{}, Len: 1})
		requireRegionError(t, err, database.ErrBlockNotFound)
	}
	t.Run("both pending", func(t *testing.T) {
		tx, err := db.Begin(true)
		require.NoError(t, err)
		defer func() { require.NoError(t, tx.Rollback()) }()
		require.NoError(t, tx.StoreBlock(first))
		require.NoError(t, tx.StoreBlock(second))
		check(t, tx)
	})
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.StoreBlock(first)
	}))
	require.NoError(t, db.Update(func(tx database.Tx) error {
		if err := tx.StoreBlock(second); err != nil {
			return err
		}
		t.Run("disk and pending", func(t *testing.T) { check(t, tx) })
		return nil
	}))
	for _, state := range []string{"disk", "reopen"} {
		if state == "reopen" {
			require.NoError(t, db.Close())
			db, err = database.Open("ffldb", path, params.Net)
			require.NoError(t, err)
		}
		require.NoError(t, db.View(func(tx database.Tx) error {
			t.Run(state, func(t *testing.T) { check(t, tx) })
			return nil
		}))
	}
}

func TestBlockLocationConsistency(t *testing.T) {
	// Older index rows can include additional bytes after the location.
	last := blockLocation{blockFileNum: 12, fileOffset: maxBlockFileSize - 512, blockLen: 512}
	row := append(serializeBlockLoc(last), make([]byte, wire.MaxBlockHeaderPayload)...)
	got, err := deserializeBlockLoc(row)
	require.NoError(t, err)
	require.Equal(t, last, got)
	f := newPruneRecoveryFixture(t)
	h := f.blocks[0].Hash()
	for _, tc := range []struct {
		name  string
		value []byte
	}{
		{"short index", row[:blockLocSize-1]},
		{"missing framing", serializeBlockLoc(blockLocation{blockLen: blockRecordOverhead - 1})},
		{"invalid length", serializeBlockLoc(blockLocation{blockLen: maxBlockFileSize + 1})},
		{"invalid offset", serializeBlockLoc(blockLocation{fileOffset: math.MaxUint32, blockLen: 512})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := f.db.Begin(true)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()
			require.NoError(t, tx.Metadata().Bucket(blockIdxBucketName).Put(h[:], tc.value))
			_, err = tx.FetchBlock(h)
			requireRegionError(t, err, database.ErrCorruption)
			_, err = tx.FetchBlockHeader(h)
			requireRegionError(t, err, database.ErrCorruption)
			_, err = tx.FetchBlockHeaders([]chainhash.Hash{*h})
			requireRegionError(t, err, database.ErrCorruption)
			_, err = tx.PruneBlocks(recoveryFileSize)
			requireRegionError(t, err, database.ErrCorruption)
		})
	}
	t.Run("short hash", func(t *testing.T) {
		err := f.db.Update(func(tx database.Tx) error {
			if err := tx.Metadata().Bucket(blockIdxBucketName).Put([]byte{1}, row); err != nil {
				return err
			}
			_, err := tx.PruneBlocks(recoveryFileSize)
			return err
		})
		requireRegionError(t, err, database.ErrCorruption)
	})
	f.checkFiles(t, 0)
	f.reopen(t)
	f.checkCurrent(t, false)
}

func TestBlockRecordLength(t *testing.T) {
	params := &chaincfg.RegressionNetParams
	store, _, err := newBlockStore(t.TempDir(), params.Net)
	require.NoError(t, err)
	file := &mockFile{maxSize: -1}
	store.writeCursor.curFile.file = file
	raw, err := btcutil.NewBlock(params.GenesisBlock).Bytes()
	require.NoError(t, err)
	loc, err := store.writeBlock(raw)
	require.NoError(t, err)
	require.Equal(t, uint32(len(raw)+12), loc.blockLen)
	got, err := store.readBlock(params.GenesisHash, loc)
	require.NoError(t, err)
	require.Equal(t, raw, got)
	require.Equal(t, len(got), cap(got))
	// Use a checksummed fixture with a different stored length. The
	// index and the length prefix must describe the same payload.
	byteOrder.PutUint32(file.data[4:8], uint32(len(raw)-1))
	end := len(file.data) - 4
	binary.BigEndian.PutUint32(file.data[end:], crc32.Checksum(file.data[:end], castagnoli))
	got, err = store.readBlock(params.GenesisHash, loc)
	requireRegionError(t, err, database.ErrCorruption)
	require.Nil(t, got)
	got, err = store.readCheckedRegion(loc, &database.BlockRegion{Hash: params.GenesisHash, Offset: 150, Len: 2})
	requireRegionError(t, err, database.ErrCorruption)
	require.Nil(t, got)
}

// A restored location can point to another complete record in the same
// network. Its length and file checksum are both valid. Reads still have
// to return the block named by the index, including in a batch.
func TestBlockLocationIdentity(t *testing.T) {
	f := newPruneRecoveryFixture(t)
	first := f.blocks[0].Hash()
	next := f.blocks[1].Hash()
	for _, read := range []string{"block", "blocks", "header", "headers", "first tx", "later region", "batch"} {
		t.Run(read, func(t *testing.T) {
			tx, err := f.db.Begin(true)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()
			index := tx.Metadata().Bucket(blockIdxBucketName)
			other := index.Get(next[:])
			require.NotEmpty(t, other)
			require.NoError(t, index.Put(first[:], other))
			hashes := []chainhash.Hash{*next, *first, *next}
			var row []byte
			var rows [][]byte
			switch read {
			case "block":
				row, err = tx.FetchBlock(first)
			case "blocks":
				rows, err = tx.FetchBlocks(hashes)
			case "header":
				row, err = tx.FetchBlockHeader(first)
			case "headers":
				rows, err = tx.FetchBlockHeaders(hashes)
			case "first tx":
				row, err = tx.FetchBlockRegion(&database.BlockRegion{Hash: first, Offset: blockHdrSize + 1, Len: 4})
			case "later region":
				row, err = tx.FetchBlockRegion(&database.BlockRegion{Hash: first, Offset: 150, Len: 5})
			case "batch":
				rows, err = tx.FetchBlockRegions([]database.BlockRegion{
					{Hash: next, Offset: 110, Len: 5},
					{Hash: first, Offset: 150, Len: 5},
					{Hash: next, Offset: 20, Len: 15},
				})
			}
			requireRegionError(t, err, database.ErrCorruption)
			require.Nil(t, row)
			require.Nil(t, rows)
		})
	}
	f.checkCurrent(t, false)
	f.reopen(t)
	f.checkCurrent(t, false)
}

type regionReadMeter struct {
	filer
	reads, bytes, failAt int
}

func (f *regionReadMeter) ReadAt(buf []byte, off int64) (int, error) {
	f.reads++
	f.bytes += len(buf)
	if f.reads == f.failAt {
		return 0, io.ErrClosedPipe
	}
	return f.filer.ReadAt(buf, off)
}

func TestBlockRegionReadPlan(t *testing.T) {
	f := newPruneRecoveryFixture(t)
	block := f.blocks[len(f.blocks)-1]
	raw, err := block.Bytes()
	require.NoError(t, err)
	wc := f.db.store.writeCursor
	file, err := f.db.store.openWriteFileFunc(wc.curFileNum, wc.curOffset)
	require.NoError(t, err)
	meter := &regionReadMeter{filer: file}
	wc.curFile.file = meter
	defer func() { wc.curFile.file = file }()
	makeRegion := func(offset, size uint32) database.BlockRegion {
		return database.BlockRegion{Hash: block.Hash(), Offset: offset, Len: size}
	}
	const prefix = blockRecordHeaderSize + blockHdrSize
	for _, tc := range []struct {
		name         string
		regions      []database.BlockRegion
		reads, bytes int
	}{
		{"header", []database.BlockRegion{makeRegion(0, blockHdrSize)}, 1, prefix},
		{"first transaction", []database.BlockRegion{makeRegion(blockHdrSize+1, 20)}, 1, prefix + 21},
		{"sparse batch", []database.BlockRegion{makeRegion(212, 4), makeRegion(127, 8), makeRegion(186, 3)}, 4, prefix + 15},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, f.db.View(func(tx database.Tx) error {
				for fail := tc.reads; fail >= 0; fail-- {
					meter.reads, meter.bytes, meter.failAt = 0, 0, fail
					rows, err := tx.FetchBlockRegions(tc.regions)
					if fail != 0 {
						require.ErrorIs(t, err, io.ErrClosedPipe)
						require.Nil(t, rows)
						require.Equal(t, fail, meter.reads)
						continue
					}
					require.NoError(t, err)
					require.Equal(t, tc.reads, meter.reads)
					require.Equal(t, tc.bytes, meter.bytes)
					require.Len(t, rows, len(tc.regions))
					for i, r := range tc.regions {
						require.Equal(t, raw[r.Offset:r.Offset+r.Len], rows[i])
						require.Equal(t, len(rows[i]), cap(rows[i]))
					}
				}
				return nil
			}))
		})
	}
}

// When a read-only handle leaves the cache, reopening its path can
// return another generation of the file. A batch that reuses one header
// check must also use the same handle for all regions of that block.
func TestBlockRegionBatchSnapshot(t *testing.T) {
	f := newPruneRecoveryFixture(t)
	const num = 1
	first, err := os.ReadFile(blockFilePath(f.path, num))
	require.NoError(t, err)
	next, err := os.ReadFile(blockFilePath(f.path, num+1))
	require.NoError(t, err)
	opens := 0
	f.db.store.openFileFunc = func(n uint32) (*lockableFile, error) {
		if n != num {
			return nil, fmt.Errorf("unexpected file %d", n)
		}
		opens++
		content := first
		if opens > 1 {
			content = next
		}
		return &lockableFile{file: &mockFile{data: content, maxSize: -1}}, nil
	}
	block := f.blocks[num]
	raw, err := block.Bytes()
	require.NoError(t, err)
	regions := []database.BlockRegion{
		{Hash: block.Hash(), Offset: 150, Len: 5},
		{Hash: block.Hash(), Offset: 0, Len: blockHdrSize},
		{Hash: block.Hash(), Offset: 76, Len: 4},
	}
	require.NoError(t, f.db.View(func(tx database.Tx) error {
		got, err := tx.FetchBlockRegions(regions)
		require.NoError(t, err)
		for i, r := range regions {
			require.Equal(t, raw[r.Offset:r.Offset+r.Len], got[i], "region %d", i)
		}
		require.Equal(t, 1, opens)
		return nil
	}))
}

// A small requested region can fit the stored length even when that
// length does not cover the header needed to identify the record.
func TestBlockRegionIncompleteHeader(t *testing.T) {
	f := newPruneRecoveryFixture(t)
	first := database.BlockRegion{Hash: f.blocks[0].Hash(), Len: 1}
	second := database.BlockRegion{Hash: f.blocks[1].Hash(), Len: 1}
	regions := []database.BlockRegion{first, second}
	tx, err := f.db.Begin(true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	index := tx.Metadata().Bucket(blockIdxBucketName)
	loc, err := deserializeBlockLoc(index.Get(second.Hash[:]))
	require.NoError(t, err)
	loc.blockLen = blockRecordOverhead + blockHdrSize - 1
	require.NoError(t, index.Put(second.Hash[:], serializeBlockLoc(loc)))

	row, err := tx.FetchBlockRegion(&second)
	requireRegionError(t, err, database.ErrCorruption)
	require.Nil(t, row)
	rows, err := tx.FetchBlockRegions(regions)
	requireRegionError(t, err, database.ErrCorruption)
	require.Nil(t, rows)
	require.NotContains(t, f.db.store.openBlockFiles, loc.blockFileNum)

	require.NoError(t, tx.Rollback())
	require.NoError(t, f.db.View(func(tx database.Tx) error {
		got, err := tx.FetchBlockRegions(regions)
		require.NoError(t, err)
		require.Len(t, got, len(regions))
		for i, block := range f.blocks[:2] {
			raw, err := block.Bytes()
			require.NoError(t, err)
			require.Equal(t, raw[:1], got[i])
		}
		return nil
	}))
}
