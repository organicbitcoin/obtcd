// Copyright (c) 2017 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/gcs/builder"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

const (
	// cfIndexName is the human-readable name for the index.
	cfIndexName = "committed filter index"
)

// Committed filters come in one flavor currently: basic. They are generated
// and dropped in pairs, and both are indexed by a block's hash.  Besides
// holding different content, they also live in different buckets.
var (
	// cfIndexParentBucketKey is the name of the parent bucket used to
	// house the index. The rest of the buckets live below this bucket.
	cfIndexParentBucketKey = []byte("cfindexparentbucket")

	// cfIndexKeys is an array of db bucket names used to house indexes of
	// block hashes to cfilters.
	cfIndexKeys = [][]byte{
		[]byte("cf0byhashidx"),
	}

	// cfHeaderKeys is an array of db bucket names used to house indexes of
	// block hashes to cf headers.
	cfHeaderKeys = [][]byte{
		[]byte("cf0headerbyhashidx"),
	}

	// cfHashKeys is an array of db bucket names used to house indexes of
	// block hashes to cf hashes.
	cfHashKeys = [][]byte{
		[]byte("cf0hashbyhashidx"),
	}

	maxFilterType = uint8(len(cfHeaderKeys) - 1)

	// zeroHash is the chainhash.Hash value of all zero bytes, defined here
	// for convenience.
	zeroHash chainhash.Hash
)

func filterIndexBucket(tx database.Tx, key []byte) (database.Bucket, error) {
	parent, err := requiredIndexBucket(tx.Metadata(), cfIndexParentBucketKey)
	if err != nil {
		return nil, err
	}
	return requiredIndexBucket(parent, key)
}

// dbFetchFilterIdxEntry retrieves a data blob from the filter index database.
// An entry's absence is not considered an error.
func dbFetchFilterIdxEntry(dbTx database.Tx, key []byte, h *chainhash.Hash) ([]byte, error) {
	idx, err := filterIndexBucket(dbTx, key)
	if err != nil {
		return nil, err
	}
	return idx.Get(h[:]), nil
}

// dbStoreFilterIdxEntry stores a data blob in the filter index database.
func dbStoreFilterIdxEntry(dbTx database.Tx, key []byte, h *chainhash.Hash, f []byte) error {
	idx, err := filterIndexBucket(dbTx, key)
	if err != nil {
		return err
	}
	return idx.Put(h[:], f)
}

// dbDeleteFilterIdxEntry deletes a data blob from the filter index database.
func dbDeleteFilterIdxEntry(dbTx database.Tx, key []byte, h *chainhash.Hash) error {
	idx, err := filterIndexBucket(dbTx, key)
	if err != nil {
		return err
	}
	return idx.Delete(h[:])
}

// CfIndex implements a committed filter (cf) by hash index.
type CfIndex struct {
	db          database.DB
	chainParams *chaincfg.Params
}

// Ensure the CfIndex type implements the Indexer interface.
var _ Indexer = (*CfIndex)(nil)

// Ensure the CfIndex type implements the NeedsInputser interface.
var _ NeedsInputser = (*CfIndex)(nil)

// NeedsInputs signals that the index requires the referenced inputs in order
// to properly create the index.
//
// This implements the NeedsInputser interface.
func (idx *CfIndex) NeedsInputs() bool {
	return true
}

// Init initializes the hash-based cf index. This is part of the Indexer
// interface.
func (idx *CfIndex) Init() error {
	return idx.db.View(func(tx database.Tx) error {
		for _, keys := range [][][]byte{cfIndexKeys, cfHeaderKeys, cfHashKeys} {
			for _, key := range keys {
				if _, err := filterIndexBucket(tx, key); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Verify the records against this block, including its inputs and its
// link to the previous filter header. An otherwise complete row can
// belong to a different block after an incomplete restore.
func (idx *CfIndex) checkResumePoint(tx *resumeView, hash *chainhash.Hash) error {
	block, _, err := tx.blockAt(hash)
	if err != nil {
		return err
	}
	spent, err := tx.blockInputs()
	if err != nil {
		return err
	}
	rows, err := basicFilterEntries(tx, block, spent)
	if err != nil {
		return err
	}
	for _, row := range rows {
		data, err := dbFetchFilterIdxEntry(tx, row.key, hash)
		if err != nil {
			return err
		}
		if !bytes.Equal(data, row.data) {
			return database.Error{ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("invalid committed filter entry %q at tip %s", row.key, hash)}
		}
	}
	return nil
}

// Key returns the database key to use for the index as a byte slice. This is
// part of the Indexer interface.
func (idx *CfIndex) Key() []byte {
	return cfIndexParentBucketKey
}

// Name returns the human-readable name of the index. This is part of the
// Indexer interface.
func (idx *CfIndex) Name() string {
	return cfIndexName
}

// Create is invoked when the indexer manager determines the index needs to
// be created for the first time. It creates buckets for the two hash-based cf
// indexes (regular only currently).
func (idx *CfIndex) Create(dbTx database.Tx) error {
	meta := dbTx.Metadata()

	cfIndexParentBucket, err := meta.CreateBucket(cfIndexParentBucketKey)
	if err != nil {
		return err
	}

	for _, bucketName := range cfIndexKeys {
		_, err = cfIndexParentBucket.CreateBucket(bucketName)
		if err != nil {
			return err
		}
	}

	for _, bucketName := range cfHeaderKeys {
		_, err = cfIndexParentBucket.CreateBucket(bucketName)
		if err != nil {
			return err
		}
	}

	for _, bucketName := range cfHashKeys {
		_, err = cfIndexParentBucket.CreateBucket(bucketName)
		if err != nil {
			return err
		}
	}

	return nil
}

type filterEntry struct {
	key, data []byte
}

// Construct exactly the same records for a live connect and a read-only
// comparison at startup. The previous header remains in the index even
// when the corresponding block body has been pruned.
func basicFilterEntries(tx database.Tx, block *btcutil.Block, spent []blockchain.SpentTxOut) ([]filterEntry, error) {
	const kind = wire.GCSFilterRegular
	prevScripts := make([][]byte, len(spent))
	for i := range spent {
		prevScripts[i] = spent[i].PkScript
	}
	f, err := builder.BuildBasicFilter(block.MsgBlock(), prevScripts)
	if err != nil {
		return nil, err
	}
	data, err := f.NBytes()
	if err != nil {
		return nil, err
	}
	hash, err := builder.GetFilterHash(f)
	if err != nil {
		return nil, err
	}

	var prevHeader chainhash.Hash
	parent := &block.MsgBlock().Header.PrevBlock
	if !parent.IsEqual(&zeroHash) {
		raw, err := dbFetchFilterIdxEntry(tx, cfHeaderKeys[kind], parent)
		if err != nil {
			return nil, err
		}
		if err := prevHeader.SetBytes(raw); err != nil {
			return nil, database.Error{
				ErrorCode:   database.ErrCorruption,
				Description: fmt.Sprintf("invalid committed filter header for parent %s", parent),
				Err:         err,
			}
		}
	}
	header, err := builder.MakeHeaderForFilter(f, prevHeader)
	if err != nil {
		return nil, err
	}
	return []filterEntry{
		{cfIndexKeys[kind], data},
		{cfHashKeys[kind], hash[:]},
		{cfHeaderKeys[kind], header[:]},
	}, nil
}

// ConnectBlock adds the committed filter records for an active block.
func (idx *CfIndex) ConnectBlock(dbTx database.Tx, block *btcutil.Block,
	stxos []blockchain.SpentTxOut) error {

	rows, err := basicFilterEntries(dbTx, block, stxos)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := dbStoreFilterIdxEntry(dbTx, row.key, block.Hash(), row.data); err != nil {
			return err
		}
	}
	return nil
}

// DisconnectBlock is invoked by the index manager when a block has been
// disconnected from the main chain.  This indexer removes the hash-to-cf
// mapping for every passed block. This is part of the Indexer interface.
func (idx *CfIndex) DisconnectBlock(dbTx database.Tx, block *btcutil.Block,
	_ []blockchain.SpentTxOut) error {

	for _, key := range cfIndexKeys {
		err := dbDeleteFilterIdxEntry(dbTx, key, block.Hash())
		if err != nil {
			return err
		}
	}

	for _, key := range cfHeaderKeys {
		err := dbDeleteFilterIdxEntry(dbTx, key, block.Hash())
		if err != nil {
			return err
		}
	}

	for _, key := range cfHashKeys {
		err := dbDeleteFilterIdxEntry(dbTx, key, block.Hash())
		if err != nil {
			return err
		}
	}

	return nil
}

// entryByBlockHash fetches a filter index entry of a particular type
// (eg. filter, filter header, etc) for a filter type and block hash.
func (idx *CfIndex) entryByBlockHash(filterTypeKeys [][]byte,
	filterType wire.FilterType, h *chainhash.Hash) ([]byte, error) {

	if uint8(filterType) > maxFilterType {
		return nil, errors.New("unsupported filter type")
	}
	key := filterTypeKeys[filterType]

	var entry []byte
	err := idx.db.View(func(dbTx database.Tx) error {
		data, err := dbFetchFilterIdxEntry(dbTx, key, h)
		if err != nil {
			return err
		}
		entry = bytes.Clone(data)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return entry, nil
}

// entriesByBlockHashes batch fetches a filter index entry of a particular type
// (eg. filter, filter header, etc) for a filter type and slice of block hashes.
func (idx *CfIndex) entriesByBlockHashes(filterTypeKeys [][]byte,
	filterType wire.FilterType, blockHashes []*chainhash.Hash) ([][]byte, error) {

	if uint8(filterType) > maxFilterType {
		return nil, errors.New("unsupported filter type")
	}
	key := filterTypeKeys[filterType]

	entries := make([][]byte, 0, len(blockHashes))
	err := idx.db.View(func(dbTx database.Tx) error {
		for _, blockHash := range blockHashes {
			entry, err := dbFetchFilterIdxEntry(dbTx, key, blockHash)
			if err != nil {
				return err
			}
			entries = append(entries, bytes.Clone(entry))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// FilterByBlockHash returns the serialized contents of a block's basic or
// committed filter.
func (idx *CfIndex) FilterByBlockHash(h *chainhash.Hash,
	filterType wire.FilterType) ([]byte, error) {
	return idx.entryByBlockHash(cfIndexKeys, filterType, h)
}

// FiltersByBlockHashes returns the serialized contents of a block's basic or
// committed filter for a set of blocks by hash.
func (idx *CfIndex) FiltersByBlockHashes(blockHashes []*chainhash.Hash,
	filterType wire.FilterType) ([][]byte, error) {
	return idx.entriesByBlockHashes(cfIndexKeys, filterType, blockHashes)
}

// FilterHeaderByBlockHash returns the serialized contents of a block's basic
// committed filter header.
func (idx *CfIndex) FilterHeaderByBlockHash(h *chainhash.Hash,
	filterType wire.FilterType) ([]byte, error) {
	return idx.entryByBlockHash(cfHeaderKeys, filterType, h)
}

// FilterHeadersByBlockHashes returns the serialized contents of a block's
// basic committed filter header for a set of blocks by hash.
func (idx *CfIndex) FilterHeadersByBlockHashes(blockHashes []*chainhash.Hash,
	filterType wire.FilterType) ([][]byte, error) {
	return idx.entriesByBlockHashes(cfHeaderKeys, filterType, blockHashes)
}

// FilterHashByBlockHash returns the serialized contents of a block's basic
// committed filter hash.
func (idx *CfIndex) FilterHashByBlockHash(h *chainhash.Hash,
	filterType wire.FilterType) ([]byte, error) {
	return idx.entryByBlockHash(cfHashKeys, filterType, h)
}

// FilterHashesByBlockHashes returns the serialized contents of a block's basic
// committed filter hash for a set of blocks by hash.
func (idx *CfIndex) FilterHashesByBlockHashes(blockHashes []*chainhash.Hash,
	filterType wire.FilterType) ([][]byte, error) {
	return idx.entriesByBlockHashes(cfHashKeys, filterType, blockHashes)
}

// NewCfIndex returns a new instance of an indexer that is used to create a
// mapping of the hashes of all blocks in the blockchain to their respective
// committed filters.
//
// It implements the Indexer interface which plugs into the IndexManager that
// in turn is used by the blockchain package. This allows the index to be
// seamlessly maintained along with the chain.
func NewCfIndex(db database.DB, chainParams *chaincfg.Params) *CfIndex {
	return &CfIndex{db: db, chainParams: chainParams}
}

// DropCfIndex drops the CF index from the provided database if exists.
func DropCfIndex(db database.DB, interrupt <-chan struct{}) error {
	return dropIndex(db, cfIndexParentBucketKey, cfIndexName, interrupt)
}

// CfIndexDropPending reports an interrupted drop even when the parent
// bucket still exists. Enabling this index would resume the drop and
// then require historical block data to rebuild it.
func CfIndexDropPending(tx database.Tx) bool {
	tips := tx.Metadata().Bucket(indexTipsBucketName)
	return tips != nil && tips.Get(indexDropKey(cfIndexParentBucketKey)) != nil
}

// CfIndexInitialized returns true if the cfindex has been created previously.
func CfIndexInitialized(db database.DB) bool {
	var exists bool
	db.View(func(dbTx database.Tx) error {
		bucket := dbTx.Metadata().Bucket(cfIndexParentBucketKey)
		exists = bucket != nil
		return nil
	})

	return exists
}
