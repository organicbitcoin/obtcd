// Copyright (c) 2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

const (
	// txIndexName is the human-readable name for the index.
	txIndexName = "transaction index"
)

var (
	// txIndexKey is the key of the transaction index and the db bucket used
	// to house it.
	txIndexKey = []byte("txbyhashidx")

	// idByHashIndexBucketName is the name of the db bucket used to house
	// the block id -> block hash index.
	idByHashIndexBucketName = []byte("idbyhashidx")

	// hashByIDIndexBucketName is the name of the db bucket used to house
	// the block hash -> block id index.
	hashByIDIndexBucketName = []byte("hashbyididx")

	// errNoBlockIDEntry is an error that indicates a requested entry does
	// not exist in the block ID index.
	errNoBlockIDEntry = errors.New("no entry in the block ID index")
)

// -----------------------------------------------------------------------------
// The transaction index consists of an entry for every transaction in the main
// chain.  In order to significantly optimize the space requirements a separate
// index which provides an internal mapping between each block that has been
// indexed and a unique ID for use within the hash to location mappings.  The ID
// is simply a sequentially incremented uint32.  This is useful because it is
// only 4 bytes versus 32 bytes hashes and thus saves a ton of space in the
// index.
//
// There are three buckets used in total.  The first bucket maps the hash of
// each transaction to the specific block location.  The second bucket maps the
// hash of each block to the unique ID and the third maps that ID back to the
// block hash.
//
// Each hash points to its most recent occurrence. Undo of the two historical
// BIP30 overwrites restores the earlier location from the original block.
//
// The serialized format for keys and values in the block hash to ID bucket is:
//   <hash> = <ID>
//
//   Field           Type              Size
//   hash            chainhash.Hash    32 bytes
//   ID              uint32            4 bytes
//   -----
//   Total: 36 bytes
//
// The serialized format for keys and values in the ID to block hash bucket is:
//   <ID> = <hash>
//
//   Field           Type              Size
//   ID              uint32            4 bytes
//   hash            chainhash.Hash    32 bytes
//   -----
//   Total: 36 bytes
//
// The serialized format for the keys and values in the tx index bucket is:
//
//   <txhash> = <block id><start offset><tx length>
//
//   Field           Type              Size
//   txhash          chainhash.Hash    32 bytes
//   block id        uint32            4 bytes
//   start offset    uint32          4 bytes
//   tx length       uint32          4 bytes
//   -----
//   Total: 44 bytes
// -----------------------------------------------------------------------------

// dbPutBlockIDIndexEntry uses an existing database transaction to update or add
// the index entries for the hash to id and id to hash mappings for the provided
// values.
func dbPutBlockIDIndexEntry(dbTx database.Tx, hash *chainhash.Hash, id uint32) error {
	// Serialize the height for use in the index entries.
	var serializedID [4]byte
	byteOrder.PutUint32(serializedID[:], id)

	// Add the block hash to ID mapping to the index.
	meta := dbTx.Metadata()
	hashIndex := meta.Bucket(idByHashIndexBucketName)
	if err := hashIndex.Put(hash[:], serializedID[:]); err != nil {
		return err
	}

	// Add the block ID to hash mapping to the index.
	idIndex := meta.Bucket(hashByIDIndexBucketName)
	return idIndex.Put(serializedID[:], hash[:])
}

// dbRemoveBlockIDIndexEntry uses an existing database transaction remove index
// entries from the hash to id and id to hash mappings for the provided hash.
func dbRemoveBlockIDIndexEntry(dbTx database.Tx, hash *chainhash.Hash) error {
	id, err := dbVerifiedBlockID(dbTx, hash)
	if err != nil {
		return err
	}
	meta := dbTx.Metadata()
	if err := meta.Bucket(idByHashIndexBucketName).Delete(hash[:]); err != nil {
		return err
	}
	var serializedID [4]byte
	byteOrder.PutUint32(serializedID[:], id)
	return meta.Bucket(hashByIDIndexBucketName).Delete(serializedID[:])
}

// dbFetchBlockIDByHash uses an existing database transaction to retrieve the
// block id for the provided hash from the index.
func dbFetchBlockIDByHash(dbTx database.Tx, hash *chainhash.Hash) (uint32, error) {
	hashIndex := dbTx.Metadata().Bucket(idByHashIndexBucketName)
	if hashIndex == nil {
		return 0, database.Error{ErrorCode: database.ErrCorruption, Description: "missing block ID index bucket"}
	}
	serializedID := hashIndex.Get(hash[:])
	if serializedID == nil {
		return 0, errNoBlockIDEntry
	}

	if len(serializedID) != 4 || byteOrder.Uint32(serializedID) == 0 {
		return 0, database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: fmt.Sprintf("invalid transaction index block ID for %v", hash),
		}
	}
	return byteOrder.Uint32(serializedID), nil
}

// dbFetchBlockHashBySerializedID uses an existing database transaction to
// retrieve the hash for the provided serialized block id from the index.
func dbFetchBlockHashBySerializedID(dbTx database.Tx, serializedID []byte) (*chainhash.Hash, error) {
	idIndex := dbTx.Metadata().Bucket(hashByIDIndexBucketName)
	if idIndex == nil {
		return nil, database.Error{ErrorCode: database.ErrCorruption, Description: "missing block hash index bucket"}
	}
	hashBytes := idIndex.Get(serializedID)
	if hashBytes == nil {
		return nil, errNoBlockIDEntry
	}

	if len(hashBytes) != chainhash.HashSize {
		return nil, database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: fmt.Sprintf("invalid transaction index block hash length %d", len(hashBytes)),
		}
	}
	var hash chainhash.Hash
	copy(hash[:], hashBytes)
	return &hash, nil
}

// dbFetchBlockHashByID uses an existing database transaction to retrieve the
// hash for the provided block id from the index.
func dbFetchBlockHashByID(dbTx database.Tx, id uint32) (*chainhash.Hash, error) {
	var serializedID [4]byte
	byteOrder.PutUint32(serializedID[:], id)
	return dbFetchBlockHashBySerializedID(dbTx, serializedID[:])
}

// dbVerifiedBlockID checks both directions before extending or removing
// an existing mapping. A damaged index must not redirect other transactions.
func dbVerifiedBlockID(tx database.Tx, hash *chainhash.Hash) (uint32, error) {
	id, err := dbFetchBlockIDByHash(tx, hash)
	if err != nil {
		return 0, err
	}
	mapped, err := dbFetchBlockHashByID(tx, id)
	if err != nil {
		return 0, err
	}
	if *mapped != *hash {
		return 0, database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: fmt.Sprintf("transaction index block ID %d maps to %v, expected %v", id, mapped, hash),
		}
	}
	return id, nil
}

// putTxIndexEntry serializes the provided values according to the format
// described about for a transaction index entry.  The target byte slice must
// be at least large enough to handle the number of bytes defined by the
// txEntrySize constant or it will panic.
func putTxIndexEntry(target []byte, blockID uint32, txLoc wire.TxLoc) {
	byteOrder.PutUint32(target, blockID)
	byteOrder.PutUint32(target[4:], uint32(txLoc.TxStart))
	byteOrder.PutUint32(target[8:], uint32(txLoc.TxLen))
}

// dbPutTxIndexEntry uses an existing database transaction to update the
// transaction index given the provided serialized data that is expected to have
// been serialized putTxIndexEntry.
func dbPutTxIndexEntry(dbTx database.Tx, txHash *chainhash.Hash, serializedData []byte) error {
	txIndex := dbTx.Metadata().Bucket(txIndexKey)
	return txIndex.Put(txHash[:], serializedData)
}

// dbFetchTxIndexEntry uses an existing database transaction to fetch the block
// region for the provided transaction hash from the transaction index.  When
// there is no entry for the provided hash, nil will be returned for the both
// the region and the error.
func dbFetchTxIndexEntry(dbTx database.Tx, txHash *chainhash.Hash) (*database.BlockRegion, error) {
	// Load the record from the database and return now if it doesn't exist.
	txIndex := dbTx.Metadata().Bucket(txIndexKey)
	if txIndex == nil {
		return nil, database.Error{ErrorCode: database.ErrCorruption, Description: "missing transaction index bucket"}
	}
	serializedData := txIndex.Get(txHash[:])
	if serializedData == nil {
		return nil, nil
	}

	// Ensure the serialized data has enough bytes to properly deserialize.
	if len(serializedData) != txEntrySize {
		return nil, database.Error{
			ErrorCode: database.ErrCorruption,
			Description: fmt.Sprintf("corrupt transaction index "+
				"entry for %s", txHash),
		}
	}

	// Load the block hash associated with the block ID.
	hash, err := dbRegionBlockHash(dbTx, serializedData[0:4])
	if err != nil {
		return nil, database.Error{
			ErrorCode: database.ErrCorruption,
			Description: fmt.Sprintf("corrupt transaction index "+
				"entry for %s: %v", txHash, err),
		}
	}

	// Deserialize the final entry.
	region := database.BlockRegion{Hash: hash}
	region.Offset = byteOrder.Uint32(serializedData[4:8])
	region.Len = byteOrder.Uint32(serializedData[8:12])
	if region.Len == 0 || uint64(region.Offset)+uint64(region.Len) > wire.MaxBlockPayload {
		return nil, database.Error{ErrorCode: database.ErrCorruption, Description: fmt.Sprintf("invalid transaction index bounds for %v", txHash)}
	}

	return &region, nil
}

// dbAddTxIndexEntries uses an existing database transaction to add a
// transaction index entry for every transaction in the passed block.
func dbAddTxIndexEntries(dbTx database.Tx, block *btcutil.Block, blockID uint32) error {
	// The offset and length of the transactions within the serialized
	// block.
	txLocs, err := block.TxLoc()
	if err != nil {
		return err
	}

	// As an optimization, allocate a single slice big enough to hold all
	// of the serialized transaction index entries for the block and
	// serialize them directly into the slice.  Then, pass the appropriate
	// subslice to the database to be written.  This approach significantly
	// cuts down on the number of required allocations.
	offset := 0
	serializedValues := make([]byte, len(block.Transactions())*txEntrySize)
	for i, tx := range block.Transactions() {
		putTxIndexEntry(serializedValues[offset:], blockID, txLocs[i])
		endOffset := offset + txEntrySize
		err := dbPutTxIndexEntry(dbTx, tx.Hash(),
			serializedValues[offset:endOffset:endOffset])
		if err != nil {
			return err
		}
		offset += txEntrySize
	}

	return nil
}

// dbRemoveTxIndexEntry uses an existing database transaction to remove the most
// recent transaction index entry for the given hash.
func dbRemoveTxIndexEntry(dbTx database.Tx, txHash *chainhash.Hash) error {
	txIndex := dbTx.Metadata().Bucket(txIndexKey)
	serializedData := txIndex.Get(txHash[:])
	if len(serializedData) == 0 {
		return fmt.Errorf("can't remove non-existent transaction %s "+
			"from the transaction index", txHash)
	}

	return txIndex.Delete(txHash[:])
}

// dbRemoveTxIndexEntries uses an existing database transaction to remove the
// latest transaction entry for every transaction in the passed block.
func dbRemoveTxIndexEntries(dbTx database.Tx, block *btcutil.Block) error {
	for _, tx := range block.Transactions() {
		err := dbRemoveTxIndexEntry(dbTx, tx.Hash())
		if err != nil {
			return err
		}
	}

	return nil
}

// TxIndex implements a transaction by hash index.  That is to say, it supports
// querying all transactions by their hash.
type TxIndex struct {
	db database.DB
}

// Ensure the TxIndex type implements the Indexer interface.
var _ Indexer = (*TxIndex)(nil)

// A persisted tip prevents the manager from creating the index again. Check
// all three buckets at startup and before changing any of them in a writer.
func checkTxIndexBuckets(tx database.Tx) error {
	meta := tx.Metadata()
	for _, name := range [][]byte{txIndexKey, idByHashIndexBucketName, hashByIDIndexBucketName} {
		if meta.Bucket(name) == nil {
			return database.Error{
				ErrorCode:   database.ErrCorruption,
				Description: fmt.Sprintf("missing transaction index bucket %q", name),
			}
		}
	}
	return nil
}

// Init implements Indexer. No block ID scan or cached cursor is needed.
func (idx *TxIndex) Init() error {
	return idx.db.View(checkTxIndexBuckets)
}

// The manager resumes after this block. A missing transaction row would
// otherwise remain missing even though both block ID mappings exist.
// Check just this block, including exact witness-aware record boundaries.
func (idx *TxIndex) checkResumePoint(tx database.Tx, hash *chainhash.Hash) error {
	id, err := dbVerifiedBlockID(tx, hash)
	if err == errNoBlockIDEntry {
		return database.Error{ErrorCode: database.ErrCorruption,
			Description: fmt.Sprintf("missing transaction index block ID mapping for tip %s", hash)}
	}
	if err != nil {
		return err
	}
	raw, err := tx.FetchBlock(hash)
	if err != nil {
		return err
	}
	var block wire.MsgBlock
	reader := bytes.NewBuffer(raw)
	locs, err := block.DeserializeTxLoc(reader)
	if err != nil || len(locs) == 0 || reader.Len() != 0 || block.BlockHash() != *hash {
		return database.Error{ErrorCode: database.ErrCorruption,
			Description: fmt.Sprintf("invalid transaction index tip block %s", hash), Err: err}
	}

	bucket := tx.Metadata().Bucket(txIndexKey)
	if bucket == nil {
		return database.Error{ErrorCode: database.ErrCorruption, Description: "missing transaction index bucket"}
	}
	var expected [txEntrySize]byte
	for i, loc := range locs {
		txid := block.Transactions[i].TxHash()
		putTxIndexEntry(expected[:], id, loc)
		if !bytes.Equal(bucket.Get(txid[:]), expected[:]) {
			return database.Error{ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("missing or inconsistent transaction index location for %s at tip %s", txid, hash)}
		}
	}
	return nil
}

// Key returns the database key to use for the index as a byte slice.
//
// This is part of the Indexer interface.
func (idx *TxIndex) Key() []byte {
	return txIndexKey
}

// Name returns the human-readable name of the index.
//
// This is part of the Indexer interface.
func (idx *TxIndex) Name() string {
	return txIndexName
}

// Create is invoked when the indexer manager determines the index needs
// to be created for the first time.  It creates the buckets for the hash-based
// transaction index and the internal block ID indexes.
//
// This is part of the Indexer interface.
func (idx *TxIndex) Create(dbTx database.Tx) error {
	meta := dbTx.Metadata()
	if _, err := meta.CreateBucket(idByHashIndexBucketName); err != nil {
		return err
	}
	if _, err := meta.CreateBucket(hashByIDIndexBucketName); err != nil {
		return err
	}
	_, err := meta.CreateBucket(txIndexKey)
	return err
}

// ConnectBlock is invoked by the index manager when a new block has been
// connected to the main chain.  This indexer adds a hash-to-transaction mapping
// for every transaction in the passed block.
//
// This is part of the Indexer interface.
func (idx *TxIndex) ConnectBlock(dbTx database.Tx, block *btcutil.Block,
	stxos []blockchain.SpentTxOut) error {

	if err := checkTxIndexBuckets(dbTx); err != nil {
		return err
	}

	// Another index may fail after this callback returns. Derive the
	// next ID from the same transaction so an aborted attach or detach
	// cannot move it. Older databases can have gaps, so block height
	// alone does not determine the next unused ID.
	var parentID uint32
	parent := &block.MsgBlock().Header.PrevBlock
	if *parent != (chainhash.Hash{}) {
		var err error
		parentID, err = dbVerifiedBlockID(dbTx, parent)
		if err != nil {
			return err
		}
	}
	id := parentID + 1
	_, err := dbFetchBlockHashByID(dbTx, id)
	if id == 0 || err == nil {
		return database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: fmt.Sprintf("transaction index block ID %d unavailable", id),
		}
	}
	if err != errNoBlockIDEntry {
		return err
	}
	if err := dbAddTxIndexEntries(dbTx, block, id); err != nil {
		return err
	}
	return dbPutBlockIDIndexEntry(dbTx, block.Hash(), id)
}

// dbRestoreBIP30Location restores only a transaction lookup, never a coin.
// TxIndex requires unpruned blocks. Reading the original coinbase location
// works for pre-existing databases without new undo records or a rescan.
func dbRestoreBIP30Location(tx database.Tx, repeat *btcutil.Block) error {
	hash, ok := blockchain.BIP30OriginalBlockHash(repeat)
	if !ok {
		return nil
	}
	id, err := dbVerifiedBlockID(tx, &hash)
	if err != nil {
		return err
	}
	data, err := tx.FetchBlock(&hash)
	if err != nil {
		return err
	}
	original, err := btcutil.NewBlockFromBytes(data)
	if err != nil {
		return err
	}
	coinbase := repeat.Transactions()[0].Hash()
	if *original.Hash() != hash || len(original.Transactions()) == 0 ||
		*original.Transactions()[0].Hash() != *coinbase {
		return database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: fmt.Sprintf("unexpected original coinbase block for %v", coinbase),
		}
	}
	locations, err := original.TxLoc()
	if err != nil {
		return err
	}
	var entry [txEntrySize]byte
	putTxIndexEntry(entry[:], id, locations[0])
	return dbPutTxIndexEntry(tx, coinbase, entry[:])
}

// DisconnectBlock is invoked by the index manager when a block has been
// disconnected from the main chain.  This indexer removes the
// hash-to-transaction mapping for every transaction in the block.
//
// This is part of the Indexer interface.
func (idx *TxIndex) DisconnectBlock(dbTx database.Tx, block *btcutil.Block,
	stxos []blockchain.SpentTxOut) error {

	if err := checkTxIndexBuckets(dbTx); err != nil {
		return err
	}

	// Remove all of the transactions in the block from the index.
	if err := dbRemoveTxIndexEntries(dbTx, block); err != nil {
		return err
	}

	if err := dbRestoreBIP30Location(dbTx, block); err != nil {
		return err
	}
	return dbRemoveBlockIDIndexEntry(dbTx, block.Hash())
}

// TxBlockRegion returns the block region for the provided transaction hash
// from the transaction index.  The block region can in turn be used to load the
// raw transaction bytes.  When there is no entry for the provided hash, nil
// will be returned for the both the entry and the error.
//
// This function is safe for concurrent access.
func (idx *TxIndex) TxBlockRegion(hash *chainhash.Hash) (*database.BlockRegion, error) {
	var region *database.BlockRegion
	err := idx.db.View(func(dbTx database.Tx) error {
		var err error
		region, err = dbFetchTxIndexEntry(dbTx, hash)
		return err
	})
	if err != nil {
		return nil, err
	}
	return region, nil
}

// FetchTransaction resolves a transaction and its containing block in one
// read snapshot. Region buffers belong to the database transaction. Decode
// and verify them before it ends. An unknown transaction returns nil values.
func (idx *TxIndex) FetchTransaction(hash *chainhash.Hash) (*btcutil.Tx, *chainhash.Hash, error) {
	var result *btcutil.Tx
	var blockHash *chainhash.Hash
	err := idx.db.View(func(tx database.Tx) error {
		region, err := dbFetchTxIndexEntry(tx, hash)
		if err != nil || region == nil {
			return err
		}
		data, err := tx.FetchBlockRegion(region)
		if err != nil {
			return err
		}
		reader := bytes.NewReader(data)
		decoded, err := btcutil.NewTxFromReader(reader)
		if err != nil || reader.Len() != 0 || *decoded.Hash() != *hash {
			return database.Error{ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("invalid transaction region for %v in block %v", hash, region.Hash), Err: err}
		}
		result, blockHash = decoded, region.Hash
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return result, blockHash, nil
}

// Confirm that a region points at a block that maps back to this ID.
func dbRegionBlockHash(tx database.Tx, id []byte) (*chainhash.Hash, error) {
	hash, err := dbFetchBlockHashBySerializedID(tx, id)
	if err != nil {
		return nil, err
	}
	reverse, err := dbFetchBlockIDByHash(tx, hash)
	if err != nil || reverse != byteOrder.Uint32(id) {
		return nil, database.Error{ErrorCode: database.ErrCorruption,
			Description: fmt.Sprintf("inconsistent block ID for indexed region in %s", hash), Err: err}
	}
	return hash, nil
}

// NewTxIndex returns a new instance of an indexer that is used to create a
// mapping of the hashes of all transactions in the blockchain to the respective
// block, location within the block, and size of the transaction.
//
// It implements the Indexer interface which plugs into the IndexManager that in
// turn is used by the blockchain package.  This allows the index to be
// seamlessly maintained along with the chain.
func NewTxIndex(db database.DB) *TxIndex {
	return &TxIndex{db: db}
}

// DropTxIndex drops the transaction index from the provided database if it
// exists.  Since the address index relies on it, the address index will also be
// dropped when it exists.
func DropTxIndex(db database.DB, interrupt <-chan struct{}) error {
	err := dropIndex(db, addrIndexKey, addrIndexName, interrupt)
	if err != nil {
		return err
	}

	return dropIndex(db, txIndexKey, txIndexName, interrupt)
}

// TxIndexInitialized returns true if the tx index has been created previously.
func TxIndexInitialized(db database.DB) bool {
	var exists bool
	db.View(func(dbTx database.Tx) error {
		bucket := dbTx.Metadata().Bucket(txIndexKey)
		exists = bucket != nil
		return nil
	})

	return exists
}
