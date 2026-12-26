// Copyright (c) 2015-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// This file contains the implementation functions for reading, writing, and
// otherwise working with the flat files that house the actual blocks.

package ffldb

import (
	"container/list"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

const (
	// blockFileExtension is the extension that's used to store the block
	// files on the disk.
	blockFileExtension = ".fdb"

	// The Bitcoin protocol encodes block height as int32, so max number of
	// blocks is 2^31.  Max block size per the protocol is 32MiB per block.
	// So the theoretical max at the time this comment was written is 64PiB
	// (pebibytes).  With files @ 512MiB each, this would require a maximum
	// of 134,217,728 files.  Thus, choose 9 digits of precision for the
	// filenames.  An additional benefit is 9 digits provides 10^9 files @
	// 512MiB each for a total of ~476.84PiB (roughly 7.4 times the current
	// theoretical max), so there is room for the max block size to grow in
	// the future.
	blockFilenameTemplate = "%09d" + blockFileExtension

	// maxOpenFiles is the max number of open files to maintain in the
	// open blocks cache.  Note that this does not include the current
	// write file, so there will typically be one more than this value open.
	maxOpenFiles = 25

	// maxBlockFileSize is the maximum size for each file used to store
	// blocks.
	//
	// NOTE: The current code uses uint32 for all offsets, so this value
	// must be less than 2^32 (4 GiB).  This is also why it's a typed
	// constant.
	maxBlockFileSize uint32 = 512 * 1024 * 1024 // 512 MiB

	// blockLocSize is the number of bytes the serialized block location
	// data that is stored in the block index.
	//
	// The serialized block location format is:
	//
	//  [0:4]  Block file (4 bytes)
	//  [4:8]  File offset (4 bytes)
	//  [8:12] Block length (4 bytes)
	blockLocSize = 12

	// Each flat-file record stores the network and payload length
	// before the serialized block and its CRC-32 after it.
	blockRecordHeaderSize = 4 + 4
	blockRecordOverhead   = blockRecordHeaderSize + crc32.Size
)

var (
	// castagnoli houses the Catagnoli polynomial used for CRC-32 checksums.
	castagnoli = crc32.MakeTable(crc32.Castagnoli)
)

// filer is an interface which acts very similar to a *os.File and is typically
// implemented by it.  It exists so the test code can provide mock files for
// properly testing corruption and file system issues.
type filer interface {
	io.Closer
	io.WriterAt
	io.ReaderAt
	Truncate(size int64) error
	Sync() error
}

// lockableFile represents a block file on disk that has been opened for either
// read or read/write access.  It also contains a read-write mutex to support
// multiple concurrent readers.
type lockableFile struct {
	sync.RWMutex
	file filer
}

// writeCursor represents the current file and offset of the block file on disk
// for performing all writes. It also contains a read-write mutex to support
// multiple concurrent readers which can reuse the file handle.
type writeCursor struct {
	sync.RWMutex

	// curFile is the current block file that will be appended to when
	// writing new blocks.
	curFile *lockableFile

	// curFileNum is the current block file number and is used to allow
	// readers to use the same open file handle.
	curFileNum uint32

	// curOffset is the offset in the current write block file where the
	// next new block will be written.
	curOffset uint32
}

// blockStore houses information used to handle reading and writing blocks (and
// part of blocks) into flat files with support for multiple concurrent readers.
type blockStore struct {
	// network is the specific network to use in the flat files for each
	// block.
	network wire.BitcoinNet

	// basePath is the base path used for the flat block files and metadata.
	basePath string

	// maxBlockFileSize is the maximum size for each file used to store
	// blocks.  It is defined on the store so the whitebox tests can
	// override the value.
	maxBlockFileSize uint32

	// The following fields are related to the flat files which hold the
	// actual blocks.   The number of open files is limited by maxOpenFiles.
	//
	// obfMutex protects concurrent access to the openBlockFiles map.  It is
	// a RWMutex so multiple readers can simultaneously access open files.
	//
	// openBlockFiles houses the open file handles for existing block files
	// which have been opened read-only along with an individual RWMutex.
	// This scheme allows multiple concurrent readers to the same file while
	// preventing the file from being closed out from under them.
	//
	// lruMutex protects concurrent access to the least recently used list
	// and lookup map.
	//
	// openBlocksLRU tracks how the open files are referenced by pushing the
	// most recently used files to the front of the list thereby trickling
	// the least recently used files to end of the list.  When a file needs
	// to be closed due to exceeding the max number of allowed open
	// files, the one at the end of the list is closed.
	//
	// fileNumToLRUElem is a mapping between a specific block file number
	// and the associated list element on the least recently used list.
	//
	// Thus, with the combination of these fields, the database supports
	// concurrent non-blocking reads across multiple and individual files
	// along with intelligently limiting the number of open file handles by
	// closing the least recently used files as needed.
	//
	// NOTE: The locking order used throughout is well-defined and MUST be
	// followed.  Failure to do so could lead to deadlocks.  In particular,
	// the locking order is as follows:
	//   1) obfMutex
	//   2) lruMutex
	//   3) writeCursor mutex
	//   4) specific file mutexes
	//
	// None of the mutexes are required to be locked at the same time, and
	// often aren't.  However, if they are to be locked simultaneously, they
	// MUST be locked in the order previously specified.
	//
	// Due to the high performance and multi-read concurrency requirements,
	// write locks should only be held for the minimum time necessary.
	obfMutex         sync.RWMutex
	lruMutex         sync.Mutex
	openBlocksLRU    *list.List // Contains uint32 block file numbers.
	fileNumToLRUElem map[uint32]*list.Element
	openBlockFiles   map[uint32]*lockableFile

	// writeCursor houses the state for the current file and location that
	// new blocks are written to.
	writeCursor *writeCursor

	// These functions are set to openFile, openWriteFile, and deleteFile by
	// default, but are exposed here to allow the whitebox tests to replace
	// them when working with mock files.
	openFileFunc      func(fileNum uint32) (*lockableFile, error)
	openWriteFileFunc func(fileNum, minimum uint32) (filer, error)
	deleteFileFunc    func(fileNum uint32) error
}

// blockLocation identifies a particular block file and location.
type blockLocation struct {
	blockFileNum uint32
	fileOffset   uint32
	blockLen     uint32
}

// deserializeBlockLoc reads the location prefix of an index entry. Its
// length includes the flat-file record framing, unlike a BlockRegion.
func deserializeBlockLoc(row []byte) (blockLocation, error) {
	if len(row) < blockLocSize {
		str := fmt.Sprintf("short block location in index: %d bytes", len(row))
		return blockLocation{}, makeDbErr(database.ErrCorruption, str, nil)
	}
	loc := blockLocation{
		blockFileNum: byteOrder.Uint32(row[0:4]),
		fileOffset:   byteOrder.Uint32(row[4:8]),
		blockLen:     byteOrder.Uint32(row[8:12]),
	}
	if loc.blockLen < blockRecordOverhead || loc.blockLen > maxBlockFileSize ||
		loc.fileOffset > maxBlockFileSize-loc.blockLen {
		str := fmt.Sprintf("invalid block location in file %d, offset %d, length %d",
			loc.blockFileNum, loc.fileOffset, loc.blockLen)
		return blockLocation{}, makeDbErr(database.ErrCorruption, str, nil)
	}
	return loc, nil
}

// serializeBlockLoc returns the serialization of the passed block location.
// This is data to be stored into the block index metadata for each block.
func serializeBlockLoc(loc blockLocation) []byte {
	// The serialized block location format is:
	//
	//  [0:4]  Block file (4 bytes)
	//  [4:8]  File offset (4 bytes)
	//  [8:12] Block length (4 bytes)
	var serializedData [12]byte
	byteOrder.PutUint32(serializedData[0:4], loc.blockFileNum)
	byteOrder.PutUint32(serializedData[4:8], loc.fileOffset)
	byteOrder.PutUint32(serializedData[8:12], loc.blockLen)
	return serializedData[:]
}

// blockFilePath returns the file path for the provided block file number.
func blockFilePath(dbPath string, fileNum uint32) string {
	fileName := fmt.Sprintf(blockFilenameTemplate, fileNum)
	return filepath.Join(dbPath, fileName)
}

// openWriteFile returns a file handle for the passed flat file number in
// read/write mode. Only a new file may be created. It is typically used
// for the current file that will have all new data appended.  Unlike openFile,
// this function does not keep track of the open file and it is not subject to
// the maxOpenFiles limit.
func (s *blockStore) openWriteFile(fileNum, minimum uint32) (filer, error) {
	// The current block file needs to be read-write so it is possible to
	// append to it.  Also, it shouldn't be part of the least recently used
	// file.
	filePath := blockFilePath(s.basePath, fileNum)
	flags := os.O_RDWR
	if minimum == 0 {
		flags |= os.O_CREATE
	}
	file, err := os.OpenFile(filePath, flags, 0666)
	if err != nil {
		if minimum != 0 && os.IsNotExist(err) {
			return nil, makeDbErr(database.ErrCorruption, "missing block file at write cursor", err)
		}
		str := fmt.Sprintf("failed to open file %q: %v", filePath, err)
		return nil, makeDbErr(database.ErrDriverSpecific, str, err)
	}
	// Never fill a lost prefix with zeroes via WriteAt or Truncate.
	if minimum != 0 {
		info, err := file.Stat()
		if err != nil {
			_ = file.Close()
			return nil, makeDbErr(database.ErrDriverSpecific, "stat block file at write cursor", err)
		}
		if info.Size() < int64(minimum) {
			_ = file.Close()
			desc := fmt.Sprintf("block file %d has %d bytes, need %d", fileNum, info.Size(), minimum)
			return nil, makeDbErr(database.ErrCorruption, desc, nil)
		}
	}

	return file, nil
}

// openFile returns a read-only file handle for the passed flat file number.
// The function also keeps track of the open files, performs least recently
// used tracking, and limits the number of open files to maxOpenFiles by closing
// the least recently used file as needed.
//
// This function MUST be called with the overall files mutex (s.obfMutex) locked
// for WRITES.
func (s *blockStore) openFile(fileNum uint32) (*lockableFile, error) {
	// Open the appropriate file as read-only.
	filePath := blockFilePath(s.basePath, fileNum)
	file, err := os.Open(filePath)
	if err != nil {
		return nil, makeDbErr(database.ErrDriverSpecific, err.Error(),
			err)
	}
	blockFile := &lockableFile{file: file}

	// Close the least recently used file if the file exceeds the max
	// allowed open files.  This is not done until after the file open in
	// case the file fails to open, there is no need to close any files.
	//
	// A write lock is required on the LRU list here to protect against
	// modifications happening as already open files are read from and
	// shuffled to the front of the list.
	//
	// Also, add the file that was just opened to the front of the least
	// recently used list to indicate it is the most recently used file and
	// therefore should be closed last.
	s.lruMutex.Lock()
	lruList := s.openBlocksLRU
	if lruList.Len() >= maxOpenFiles {
		lruFileNum := lruList.Back().Value.(uint32)
		s.closeFile(lruFileNum)
	}
	s.fileNumToLRUElem[fileNum] = lruList.PushFront(fileNum)
	s.lruMutex.Unlock()

	// Store a reference to it in the open block files map.
	s.openBlockFiles[fileNum] = blockFile

	return blockFile, nil
}

// closeFile removes a cached reader and its LRU entry. The caller must
// hold obfMutex for writing and lruMutex, in that order.
func (s *blockStore) closeFile(fileNum uint32) {
	blockFile := s.openBlockFiles[fileNum]
	if blockFile == nil {
		return
	}

	// Close the old file under the write lock for the file in case
	// any readers are currently reading from it so it's not closed
	// out from under them.
	blockFile.Lock()
	_ = blockFile.file.Close()
	blockFile.Unlock()

	if elem := s.fileNumToLRUElem[fileNum]; elem != nil {
		s.openBlocksLRU.Remove(elem)
	}
	delete(s.openBlockFiles, fileNum)
	delete(s.fileNumToLRUElem, fileNum)
}

// deleteFile removes the block file for the passed flat file number.  The file
// must already be closed and it is the responsibility of the caller to do any
// other state cleanup necessary.
func (s *blockStore) deleteFile(fileNum uint32) error {
	filePath := blockFilePath(s.basePath, fileNum)
	blockFile := s.openBlockFiles[fileNum]
	if blockFile != nil {
		err := fmt.Errorf("attempted to delete open file at %v", filePath)
		return makeDbErr(database.ErrDriverSpecific, err.Error(), err)
	}
	// A rollover can fail before creating its next file. Both rollback
	// and a resumed prune have already reached their goal if it is absent.
	if err := os.Remove(filePath); err != nil && !os.IsNotExist(err) {
		return makeDbErr(database.ErrDriverSpecific, err.Error(), err)
	}

	return nil
}

// blockFile attempts to return an existing file handle for the passed flat file
// number if it is already open as well as marking it as most recently used.  It
// will also open the file when it's not already open subject to the rules
// described in openFile.
//
// NOTE: The returned block file will already have the read lock acquired and
// the caller MUST call .RUnlock() to release it once it has finished all read
// operations.  This is necessary because otherwise it would be possible for a
// separate goroutine to close the file after it is returned from here, but
// before the caller has acquired a read lock.
func (s *blockStore) blockFile(fileNum uint32) (*lockableFile, error) {
	// When the requested block file is open for writes, return it.
	wc := s.writeCursor
	wc.RLock()
	if fileNum == wc.curFileNum {
		obf := wc.curFile
		obf.RLock()
		if obf.file != nil {
			wc.RUnlock()
			return obf, nil
		}
		obf.RUnlock()
	}
	wc.RUnlock()

	// Try to return an open file under the overall files read lock.
	s.obfMutex.RLock()
	if obf, ok := s.openBlockFiles[fileNum]; ok {
		s.lruMutex.Lock()
		s.openBlocksLRU.MoveToFront(s.fileNumToLRUElem[fileNum])
		s.lruMutex.Unlock()

		obf.RLock()
		s.obfMutex.RUnlock()
		return obf, nil
	}
	s.obfMutex.RUnlock()

	// Since the file isn't open already, need to check the open block files
	// map again under write lock in case multiple readers got here and a
	// separate one is already opening the file.
	s.obfMutex.Lock()
	if obf, ok := s.openBlockFiles[fileNum]; ok {
		obf.RLock()
		s.obfMutex.Unlock()
		return obf, nil
	}

	// The file isn't open, so open it while potentially closing the least
	// recently used one as needed.
	obf, err := s.openFileFunc(fileNum)
	if err != nil {
		s.obfMutex.Unlock()
		return nil, err
	}
	obf.RLock()
	s.obfMutex.Unlock()
	return obf, nil
}

// writeData is a helper function for writeBlock which writes the provided data
// at the current write offset and updates the write cursor accordingly.  The
// field name parameter is only used when there is an error to provide a nicer
// error message.
//
// The write cursor will be advanced the number of bytes actually written in the
// event of failure.
//
// NOTE: This function MUST be called with the write cursor current file lock
// held and must only be called during a write transaction so it is effectively
// locked for writes.  Also, the write cursor current file must NOT be nil.
func (s *blockStore) writeData(data []byte, fieldName string) error {
	wc := s.writeCursor
	n, err := wc.curFile.file.WriteAt(data, int64(wc.curOffset))
	wc.curOffset += uint32(n)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		str := fmt.Sprintf("failed to write %s to file %d at "+
			"offset %d: %v", fieldName, wc.curFileNum,
			wc.curOffset-uint32(n), err)
		return makeDbErr(database.ErrDriverSpecific, str, err)
	}

	return nil
}

// writeBlock appends the specified raw block bytes to the store's write cursor
// location and increments it accordingly.  When the block would exceed the max
// file size for the current flat file, this function will close the current
// file, create the next file, update the write cursor, and write the block to
// the new file.
//
// The write cursor will also be advanced the number of bytes actually written
// in the event of failure.
//
// Format: <network><block length><serialized block><checksum>
func (s *blockStore) writeBlock(rawBlock []byte) (blockLocation, error) {
	// Compute how many bytes will be written.
	// 4 bytes each for block network + 4 bytes for block length +
	// length of raw block + 4 bytes for checksum.
	blockLen := uint32(len(rawBlock))
	fullLen := blockLen + blockRecordOverhead

	// Move to the next block file if adding the new block would exceed the
	// max allowed size for the current block file.  Also detect overflow
	// to be paranoid, even though it isn't possible currently, numbers
	// might change in the future to make it possible.
	//
	// NOTE: The writeCursor.offset field isn't protected by the mutex
	// since it's only read/changed during this function which can only be
	// called during a write transaction, of which there can be only one at
	// a time.
	wc := s.writeCursor
	finalOffset := wc.curOffset + fullLen
	if finalOffset < wc.curOffset || finalOffset > s.maxBlockFileSize {
		// The next number must fit both the serialized cursor and the
		// native file scan. Never wrap around to file zero.
		if wc.curFileNum >= min(math.MaxUint32, math.MaxInt) {
			return blockLocation{}, makeDbErr(database.ErrDriverSpecific,
				"block file number exhausted", nil)
		}

		// This is done under the write cursor lock since the curFileNum
		// field is accessed elsewhere by readers.
		//
		// Close the current write file to force a read-only reopen
		// with LRU tracking.  The close is done under the write lock
		// for the file to prevent it from being closed out from under
		// any readers currently reading from it.
		wc.Lock()
		wc.curFile.Lock()
		// After reopening, the first append can already be in the
		// next file. Verify the committed tail before moving past it.
		if wc.curFile.file == nil && wc.curOffset != 0 {
			file, err := s.openWriteFileFunc(wc.curFileNum, wc.curOffset)
			if err != nil {
				wc.curFile.Unlock()
				wc.Unlock()
				return blockLocation{}, err
			}
			wc.curFile.file = file
		}
		if wc.curFile.file != nil {
			// A later commit syncs the current file only. Flush this one
			// before advancing the write cursor across the file boundary.
			if err := wc.curFile.file.Sync(); err != nil {
				wc.curFile.Unlock()
				wc.Unlock()
				return blockLocation{}, makeDbErr(database.ErrDriverSpecific, "failed to sync completed block file", err)
			}
			err := wc.curFile.file.Close()
			wc.curFile.file = nil
			if err != nil {
				wc.curFile.Unlock()
				wc.Unlock()
				return blockLocation{}, makeDbErr(database.ErrDriverSpecific,
					"failed to close completed block file", err)
			}
		}
		wc.curFile.Unlock()

		// Start writes into next file.
		wc.curFileNum++
		wc.curOffset = 0
		wc.Unlock()
	}

	// All writes are done under the write lock for the file to ensure any
	// readers are finished and blocked first.
	wc.curFile.Lock()
	defer wc.curFile.Unlock()

	// Open the current file if needed.  This will typically only be the
	// case when moving to the next file to write to or on initial database
	// load.  However, it might also be the case if rollbacks happened after
	// file writes started during a transaction commit.
	if wc.curFile.file == nil {
		file, err := s.openWriteFileFunc(wc.curFileNum, wc.curOffset)
		if err != nil {
			return blockLocation{}, err
		}
		wc.curFile.file = file
	}

	// Bitcoin network.
	origOffset := wc.curOffset
	hasher := crc32.New(castagnoli)
	var scratch [4]byte
	byteOrder.PutUint32(scratch[:], uint32(s.network))
	if err := s.writeData(scratch[:], "network"); err != nil {
		return blockLocation{}, err
	}
	_, _ = hasher.Write(scratch[:])

	// Block length.
	byteOrder.PutUint32(scratch[:], blockLen)
	if err := s.writeData(scratch[:], "block length"); err != nil {
		return blockLocation{}, err
	}
	_, _ = hasher.Write(scratch[:])

	// Serialized block.
	if err := s.writeData(rawBlock, "block"); err != nil {
		return blockLocation{}, err
	}
	_, _ = hasher.Write(rawBlock)

	// Castagnoli CRC-32 as a checksum of all the previous.
	if err := s.writeData(hasher.Sum(nil), "checksum"); err != nil {
		return blockLocation{}, err
	}

	loc := blockLocation{
		blockFileNum: wc.curFileNum,
		fileOffset:   origOffset,
		blockLen:     fullLen,
	}
	return loc, nil
}

// discardReader lets the next read reopen the path after an I/O failure.
// Release the file lock before taking the cache locks. Another reader may
// already have reopened this number, or the handle may be the active writer.
func (s *blockStore) discardReader(fileNum uint32, failed *lockableFile) {
	s.obfMutex.Lock()
	defer s.obfMutex.Unlock()
	if s.openBlockFiles[fileNum] != failed {
		return
	}
	s.lruMutex.Lock()
	s.closeFile(fileNum)
	s.lruMutex.Unlock()
}

// A recordReader holds one file read lock across the header and any
// additional data taken from that record. A failed operation invalidates
// only its own cached descriptor, including when a complete read turns
// out to be a record for another block.
type recordReader struct {
	store *blockStore
	file  *lockableFile
	loc   blockLocation
}

func (s *blockStore) recordReader(loc blockLocation) (recordReader, error) {
	file, err := s.blockFile(loc.blockFileNum)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			desc := fmt.Sprintf("missing indexed block file %d", loc.blockFileNum)
			return recordReader{}, makeDbErr(database.ErrCorruption, desc, err)
		}
		return recordReader{}, err
	}
	return recordReader{store: s, file: file, loc: loc}, nil
}

func (r recordReader) release(err error) {
	r.file.RUnlock()
	if err != nil {
		r.store.discardReader(r.loc.blockFileNum, r.file)
	}
}

// read uses offsets relative to the start of the framed record.
func (r recordReader) read(offset, size uint32) ([]byte, error) {
	position := int64(r.loc.fileOffset) + int64(offset)
	data := make([]byte, size)
	n, err := r.file.file.ReadAt(data, position)
	// ReaderAt permits EOF with a complete read at the file boundary.
	if n == len(data) && (err == nil || err == io.EOF) {
		return data, nil
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	code := database.ErrDriverSpecific
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		code = database.ErrCorruption
	}
	desc := fmt.Sprintf("read %d of %d indexed bytes from block file %d at offset %d", n, size, r.loc.blockFileNum, position)
	return nil, makeDbErr(code, desc, err)
}

// readBlock reads the specified block record and returns the serialized block.
// It ensures the integrity of the block data by checking that the serialized
// network matches the current network associated with the block store and
// comparing the calculated checksum against the one stored in the flat file.
// This function also automatically handles all file management such as opening
// and closing files as necessary to stay within the maximum allowed open files
// limit.
//
// Missing or incomplete data and inconsistent checksums are reported
// as ErrCorruption.
func (s *blockStore) readBlock(hash *chainhash.Hash, loc blockLocation) (_ []byte, err error) {
	reader, err := s.recordReader(loc)
	if err != nil {
		return nil, err
	}
	defer func() { reader.release(err) }()
	serializedData, err := reader.read(0, loc.blockLen)
	if err != nil {
		return nil, err
	}
	n := len(serializedData)

	// Calculate the checksum of the read data and ensure it matches the
	// serialized checksum.  This will detect any data corruption in the
	// flat file without having to do much more expensive merkle root
	// calculations on the loaded block.
	serializedChecksum := binary.BigEndian.Uint32(serializedData[n-4:])
	calculatedChecksum := crc32.Checksum(serializedData[:n-4], castagnoli)
	if serializedChecksum != calculatedChecksum {
		str := fmt.Sprintf("block data for block %s checksum "+
			"does not match - got %x, want %x", hash,
			calculatedChecksum, serializedChecksum)
		return nil, makeDbErr(database.ErrCorruption, str, nil)
	}

	if err := s.checkRecordPrefix(hash, loc, serializedData); err != nil {
		return nil, err
	}
	end := n - crc32.Size
	payload := serializedData[blockRecordHeaderSize:end:end]
	if err := checkBlockIdentity(hash, payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// checkRecordPrefix checks the framing shared by full and partial reads.
func (s *blockStore) checkRecordPrefix(hash *chainhash.Hash, loc blockLocation, serializedData []byte) error {
	// The network associated with the block must match the current active
	// network, otherwise somebody probably put the block files for the
	// wrong network in the directory.
	serializedNet := byteOrder.Uint32(serializedData[:4])
	if serializedNet != uint32(s.network) {
		str := fmt.Sprintf("block data for block %s is for the "+
			"wrong network - got %d, want %d", hash, serializedNet,
			uint32(s.network))
		return makeDbErr(database.ErrDriverSpecific, str, nil)
	}

	// The index and the length stored in the record must
	// agree on how many bytes are part of the serialized block.
	payloadLen := byteOrder.Uint32(serializedData[4:blockRecordHeaderSize])
	if payloadLen != loc.blockLen-blockRecordOverhead {
		str := fmt.Sprintf("inconsistent block length for %s: got %d, want %d",
			hash, payloadLen, loc.blockLen-blockRecordOverhead)
		return makeDbErr(database.ErrCorruption, str, nil)
	}
	return nil
}

// readCheckedRegion verifies the block identity for a bounds-checked
// region. Fetch the header and the first transaction in a single read
// when possible. For later transactions avoid loading the intervening
// data, which can span most of the block.
func (s *blockStore) readCheckedRegion(loc blockLocation, r *database.BlockRegion) (_ []byte, err error) {
	reader, err := s.recordReader(loc)
	if err != nil {
		return nil, err
	}
	defer func() { reader.release(err) }()
	return reader.checkedRegion(r)
}

func (reader recordReader) checkedRegion(r *database.BlockRegion) ([]byte, error) {
	if reader.loc.blockLen < blockRecordOverhead+blockHdrSize {
		return nil, makeDbErr(database.ErrCorruption, "block record has no complete header", nil)
	}
	end := r.Offset + r.Len
	size := uint32(blockHdrSize)
	if r.Offset <= blockHdrSize+wire.MaxVarIntPayload {
		size = max(size, end)
	}
	data, err := reader.read(0, blockRecordHeaderSize+size)
	if err != nil {
		return nil, err
	}
	if err := reader.store.checkRecordPrefix(r.Hash, reader.loc, data); err != nil {
		return nil, err
	}
	payload := data[blockRecordHeaderSize:]
	if err := checkBlockIdentity(r.Hash, payload); err != nil {
		return nil, err
	}
	if end <= size {
		return payload[r.Offset:end:end], nil
	}
	return reader.read(blockRecordHeaderSize+r.Offset, r.Len)
}

// readRegionBatch reads a nonempty group of bounds-checked regions
// for the same block. Keep the handle used to check the first header
// until the entire group is complete.
func (s *blockStore) readRegionBatch(group []bulkFetchData, regions []database.BlockRegion, dest [][]byte) (err error) {
	reader, err := s.recordReader(*group[0].blockLocation)
	if err != nil {
		return err
	}
	defer func() { reader.release(err) }()
	for i, item := range group {
		idx := item.replyIndex
		r := &regions[idx]
		if i == 0 {
			dest[idx], err = reader.checkedRegion(r)
		} else {
			dest[idx], err = reader.read(blockRecordHeaderSize+r.Offset, r.Len)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// checkActiveFile verifies an already open writer. The first open checks
// the committed length, but an open descriptor can outlive a file restore
// or a mount change. The minimum is the length that must survive the
// current operation, including a rollback. Hold both cursor locks.
func (s *blockStore) checkActiveFile(minimum uint32) error {
	wc := s.writeCursor
	file, ok := wc.curFile.file.(*os.File)
	if !ok {
		// No writer yet, or an in-memory file without a filesystem path.
		return nil
	}
	opened, err := file.Stat()
	if err != nil {
		return makeDbErr(database.ErrDriverSpecific, "stat active block writer", err)
	}
	current, err := os.Stat(blockFilePath(s.basePath, wc.curFileNum))
	if err != nil && !os.IsNotExist(err) {
		return makeDbErr(database.ErrDriverSpecific, "stat active block path", err)
	}
	if err != nil || !os.SameFile(opened, current) || current.Size() < int64(minimum) {
		desc := fmt.Sprintf("active block file %d changed at offset %d", wc.curFileNum, minimum)
		return makeDbErr(database.ErrCorruption, desc, err)
	}
	return nil
}

// syncBlocks performs a file system sync on the flat file associated with the
// store's current write cursor.  It is safe to call even when there is not a
// current write file in which case it will have no effect.
//
// This is used when flushing cached metadata updates to disk to ensure all the
// block data is fully written before updating the metadata.  This ensures the
// metadata and block data can be properly reconciled in failure scenarios.
func (s *blockStore) syncBlocks() error {
	wc := s.writeCursor
	wc.RLock()
	defer wc.RUnlock()

	// Nothing to do if there is no current file associated with the write
	// cursor.
	wc.curFile.RLock()
	defer wc.curFile.RUnlock()
	if wc.curFile.file == nil {
		return nil
	}
	if err := s.checkActiveFile(wc.curOffset); err != nil {
		return err
	}

	// Sync the file to disk.
	if err := wc.curFile.file.Sync(); err != nil {
		str := fmt.Sprintf("failed to sync file %d: %v", wc.curFileNum,
			err)
		return makeDbErr(database.ErrDriverSpecific, str, err)
	}

	return nil
}

// handleRollback restores the logical write cursor even if an I/O failure
// prevents physical cleanup. The caller must report any cleanup error and
// reconciliation must not publish a partially recovered database.
func (s *blockStore) handleRollback(oldBlockFileNum, oldBlockOffset uint32) error {
	// Grab the write cursor mutex since it is modified throughout this
	// function.
	wc := s.writeCursor
	s.obfMutex.Lock()
	defer s.obfMutex.Unlock()
	wc.Lock()
	defer wc.Unlock()

	// Nothing to do if the rollback point is the same as the current write
	// cursor.
	if wc.curFileNum == oldBlockFileNum && wc.curOffset == oldBlockOffset {
		return nil
	}

	// Regardless of any failures that happen below, reposition the write
	// cursor to the old block file and offset.
	defer func() {
		wc.curFileNum = oldBlockFileNum
		wc.curOffset = oldBlockOffset
	}()

	log.Debugf("ROLLBACK: Rolling back to file %d, offset %d",
		oldBlockFileNum, oldBlockOffset)

	// Close the current write file if it needs to be deleted.  Then delete
	// all files that are newer than the provided rollback file while
	// also moving the write cursor file backwards accordingly.
	if wc.curFileNum > oldBlockFileNum {
		wc.curFile.Lock()
		file := wc.curFile.file
		wc.curFile.file = nil
		if file != nil {
			if err := file.Close(); err != nil {
				wc.curFile.Unlock()
				return fmt.Errorf("close block file %d: %w", wc.curFileNum, err)
			}
		}
		wc.curFile.Unlock()
	}
	for ; wc.curFileNum > oldBlockFileNum; wc.curFileNum-- {
		if err := s.deleteFileFunc(wc.curFileNum); err != nil {
			return fmt.Errorf("delete block file %d: %w", wc.curFileNum, err)
		}
	}

	wc.curFile.Lock()
	defer wc.curFile.Unlock()
	if wc.curFile.file == nil {
		file, err := s.openWriteFileFunc(wc.curFileNum, oldBlockOffset)
		if err != nil {
			return fmt.Errorf("open block file %d: %w", wc.curFileNum, err)
		}
		wc.curFile.file = file
	}
	// A partial write may have lost its tail. Check only the prefix
	// that must survive before Truncate can extend it with zeroes.
	if err := s.checkActiveFile(oldBlockOffset); err != nil {
		return err
	}
	if err := wc.curFile.file.Truncate(int64(oldBlockOffset)); err != nil {
		return fmt.Errorf("truncate block file %d: %w", wc.curFileNum, err)
	}
	if err := wc.curFile.file.Sync(); err != nil {
		return fmt.Errorf("sync block file %d: %w", wc.curFileNum, err)
	}
	return nil
}

// scanBlockFiles searches the database directory for all flat block files to
// find the first file, last file, and the end of the most recent file.  The
// position at the last file is considered the current write cursor which is
// also stored in the metadata.  Thus, it is used to detect unexpected shutdowns
// in the middle of writes so the block files can be reconciled.
func scanBlockFiles(dbPath string) (int, int, uint32, error) {
	// The path is literal, even if it contains pattern characters. File
	// numbers can exceed the minimum nine-digit padding, so compare them
	// numerically. A pruned store need not start at file zero.
	entries, err := os.ReadDir(dbPath)
	if err != nil {
		return 0, 0, 0, err
	}
	first, last := -1, -1
	var count uint64
	for _, entry := range entries {
		name := entry.Name()
		stem, ok := strings.CutSuffix(name, blockFileExtension)
		if !ok {
			continue
		}
		number, err := strconv.ParseUint(stem, 10, 32)
		if err != nil || number > math.MaxInt || fmt.Sprintf(blockFilenameTemplate, number) != name {
			return 0, 0, 0, fmt.Errorf("invalid block file name %q", name)
		}
		if entry.IsDir() {
			return 0, 0, 0, fmt.Errorf("block file %q is a directory", name)
		}
		n := int(number)
		count++
		if first < 0 || n < first {
			first = n
		}
		if n > last {
			last = n
		}
	}
	if last < 0 {
		return -1, -1, 0, nil
	}
	// Numbers are unique because only canonical names are accepted.
	// Pruning may remove a prefix, never an interior file. Check the
	// span without iterating over potentially absent file numbers.
	if uint64(last-first)+1 != count {
		desc := fmt.Sprintf("missing block files between %d and %d (%d present)", first, last, count)
		return 0, 0, 0, makeDbErr(database.ErrCorruption, desc, nil)
	}

	size, err := blockFileSize(dbPath, uint32(last))
	if err != nil {
		return 0, 0, 0, err
	}
	log.Tracef("Scan found latest block file #%d with length %d", last, size)
	return first, last, size, nil
}

// blockFileSize checks that an on-disk length fits the write cursor.
func blockFileSize(dbPath string, fileNum uint32) (uint32, error) {
	path := blockFilePath(dbPath, fileNum)
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > math.MaxUint32 {
		return 0, fmt.Errorf("invalid block file %q with size %d", path, info.Size())
	}
	return uint32(info.Size()), nil
}

// newBlockStore returns a block store and the first file still present
// on disk. An empty store starts at file zero.
func newBlockStore(basePath string, network wire.BitcoinNet) (*blockStore, uint32, error) {
	// Look for the end of the latest block to file to determine what the
	// write cursor position is from the viewpoint of the block files on
	// disk.
	first, fileNum, fileOff, err := scanBlockFiles(basePath)
	if err != nil {
		return nil, 0, err
	}
	if fileNum == -1 {
		first = 0
		fileNum = 0
		fileOff = 0
	}

	store := &blockStore{
		network:          network,
		basePath:         basePath,
		maxBlockFileSize: maxBlockFileSize,
		openBlockFiles:   make(map[uint32]*lockableFile),
		openBlocksLRU:    list.New(),
		fileNumToLRUElem: make(map[uint32]*list.Element),

		writeCursor: &writeCursor{
			curFile:    &lockableFile{},
			curFileNum: uint32(fileNum),
			curOffset:  fileOff,
		},
	}
	store.openFileFunc = store.openFile
	store.openWriteFileFunc = store.openWriteFile
	store.deleteFileFunc = store.deleteFile
	return store, uint32(first), nil
}
