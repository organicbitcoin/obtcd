// Copyright (c) 2015-2017 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/wire"
)

const (
	// blockHdrSize is the size of a block header.  This is simply the
	// constant from wire and is only provided here for convenience since
	// wire.MaxBlockHeaderPayload is quite long.
	blockHdrSize = wire.MaxBlockHeaderPayload

	// latestUtxoSetBucketVersion is the current version of the utxo set
	// bucket that is used to track all unspent outputs.
	latestUtxoSetBucketVersion = 2

	// latestSpendJournalBucketVersion is the current version of the spend
	// journal bucket that is used to track all spent transactions for use
	// in reorgs.
	latestSpendJournalBucketVersion = 1
)

var (
	// blockIndexBucketName is the name of the db bucket used to house to the
	// block headers and contextual information.
	blockIndexBucketName = []byte("blockheaderidx")

	// hashIndexBucketName is the name of the db bucket used to house to the
	// block hash -> block height index.
	hashIndexBucketName = []byte("hashidx")

	// heightIndexBucketName is the name of the db bucket used to house to
	// the block height -> block hash index.
	heightIndexBucketName = []byte("heightidx")

	// chainStateKeyName is the name of the db key used to store the best
	// chain state.
	chainStateKeyName = []byte("chainstate")

	// utxoStateConsistencyKeyName is the name of the db key used to store the
	// consistency status of the utxo state.
	utxoStateConsistencyKeyName = []byte("utxostateconsistency")

	// spendJournalVersionKeyName is the name of the db key used to store
	// the version of the spend journal currently in the database.
	spendJournalVersionKeyName = []byte("spendjournalversion")

	// spendJournalBucketName is the name of the db bucket used to house
	// transactions outputs that are spent in each block.
	spendJournalBucketName = []byte("spendjournal")

	// utxoSetVersionKeyName is the name of the db key used to store the
	// version of the utxo set currently in the database.
	utxoSetVersionKeyName = []byte("utxosetversion")

	// utxoSetBucketName is the name of the db bucket used to house the
	// unspent transaction output set.
	utxoSetBucketName = []byte("utxosetv2")

	// legacyUtxoSetBucketName holds outputs still waiting for migration.
	legacyUtxoSetBucketName = []byte("utxoset")

	// byteOrder is the preferred byte order used for serializing numeric
	// fields for storage in the database.
	byteOrder = binary.LittleEndian
)

// errNotInMainChain signifies that a block hash or height that is not in the
// main chain was requested.
type errNotInMainChain string

// Error implements the error interface.
func (e errNotInMainChain) Error() string {
	return string(e)
}

// IsNotInMainChainErr reports a direct lookup miss on the active chain.
// Storage failures, including errors joined with a miss, must be handled
// separately.
func IsNotInMainChainErr(err error) bool {
	_, ok := err.(errNotInMainChain)
	return ok
}

// errDeserialize signifies that a problem was encountered when deserializing
// data.
type errDeserialize string

// Error implements the error interface.
func (e errDeserialize) Error() string {
	return string(e)
}

// isDeserializeErr returns whether or not the passed error is an errDeserialize
// error.
func isDeserializeErr(err error) bool {
	_, ok := err.(errDeserialize)
	return ok
}

// isDbBucketNotFoundErr returns whether or not the passed error is a
// database.Error with an error code of database.ErrBucketNotFound.
func isDbBucketNotFoundErr(err error) bool {
	dbErr, ok := err.(database.Error)
	return ok && dbErr.ErrorCode == database.ErrBucketNotFound
}

// dbFetchVersion fetches an individual version with the given key from the
// metadata bucket.  It is primarily used to track versions on entities such as
// buckets.  It returns zero if the provided key does not exist.
func dbFetchVersion(dbTx database.Tx, key []byte) (uint32, error) {
	serialized := dbTx.Metadata().Get(key)
	if serialized == nil {
		return 0, nil
	}
	if len(serialized) != 4 || byteOrder.Uint32(serialized) == 0 {
		return 0, database.Error{ErrorCode: database.ErrCorruption,
			Description: fmt.Sprintf("invalid version record for %s", key)}
	}
	return byteOrder.Uint32(serialized), nil
}

// dbPutVersion uses an existing database transaction to update the provided
// key in the metadata bucket to the given version.  It is primarily used to
// track versions on entities such as buckets.
func dbPutVersion(dbTx database.Tx, key []byte, version uint32) error {
	var serialized [4]byte
	byteOrder.PutUint32(serialized[:], version)
	return dbTx.Metadata().Put(key, serialized[:])
}

// -----------------------------------------------------------------------------
// The transaction spend journal consists of an entry for each block connected
// to the main chain which contains the transaction outputs the block spends
// serialized such that the order is the reverse of the order they were spent.
//
// This is required because reorganizing the chain necessarily entails
// disconnecting blocks to get back to the point of the fork which implies
// unspending all of the transaction outputs that each block previously spent.
// Since the utxo set, by definition, only contains unspent transaction outputs,
// the spent transaction outputs must be resurrected from somewhere.  There is
// more than one way this could be done, however this is the most straight
// forward method that does not require having a transaction index and unpruned
// blockchain.
//
// NOTE: This format is NOT self describing.  The additional details such as
// the number of entries (transaction inputs) are expected to come from the
// block itself and the utxo set (for legacy entries).  The rationale in doing
// this is to save space.  This is also the reason the spent outputs are
// serialized in the reverse order they are spent because later transactions are
// allowed to spend outputs from earlier ones in the same block.
//
// The reserved field below used to keep track of the version of the containing
// transaction when the height in the header code was non-zero, however the
// height is always non-zero now, but keeping the extra reserved field allows
// backwards compatibility.
//
// The serialized format is:
//
//   [<header code><reserved><compressed txout>],...
//
//   Field                Type     Size
//   header code          VLQ      variable
//   reserved             byte     1
//   compressed txout
//     compressed amount  VLQ      variable
//     compressed script  []byte   variable
//
// The serialized header code format is:
//   bit 0 - containing transaction is a coinbase
//   bits 1-x - height of the block that contains the spent txout
//
// Example 1:
// From block 170 in main blockchain.
//
//    1300320511db93e1dcdb8a016b49840f8c53bc1eb68a382e97b1482ecad7b148a6909a5c
//    <><><------------------------------------------------------------------>
//     | |                                  |
//     | reserved                  compressed txout
//    header code
//
//  - header code: 0x13 (coinbase, height 9)
//  - reserved: 0x00
//  - compressed txout 0:
//    - 0x32: VLQ-encoded compressed amount for 5000000000 (50 BTC)
//    - 0x05: special script type pay-to-pubkey
//    - 0x11...5c: x-coordinate of the pubkey
//
// Example 2:
// Adapted from block 100025 in main blockchain.
//
//    8b99700091f20f006edbc6c4d31bae9f1ccc38538a114bf42de65e868b99700086c64700b2fb57eadf61e106a100a7445a8c3f67898841ec
//    <----><><----------------------------------------------><----><><---------------------------------------------->
//     |    |                         |                        |    |                         |
//     |    reserved         compressed txout                  |    reserved         compressed txout
//    header code                                          header code
//
//  - Last spent output:
//    - header code: 0x8b9970 (not coinbase, height 100024)
//    - reserved: 0x00
//    - compressed txout:
//      - 0x91f20f: VLQ-encoded compressed amount for 34405000000 (344.05 BTC)
//      - 0x00: special script type pay-to-pubkey-hash
//      - 0x6e...86: pubkey hash
//  - Second to last spent output:
//    - header code: 0x8b9970 (not coinbase, height 100024)
//    - reserved: 0x00
//    - compressed txout:
//      - 0x86c647: VLQ-encoded compressed amount for 13761000000 (137.61 BTC)
//      - 0x00: special script type pay-to-pubkey-hash
//      - 0xb2...ec: pubkey hash
// -----------------------------------------------------------------------------

// SpentTxOut contains a spent transaction output and potentially additional
// contextual information such as whether or not it was contained in a coinbase
// transaction, the version of the transaction it was contained in, and which
// block height the containing transaction was included in.  As described in
// the comments above, the additional contextual information will only be valid
// when this spent txout is spending the last unspent output of the containing
// transaction.
type SpentTxOut struct {
	// Amount is the amount of the output.
	Amount int64

	// PkScript is the public key script for the output.
	PkScript []byte

	// Height is the height of the block containing the creating tx.
	Height int32

	// Denotes if the creating tx is a coinbase.
	IsCoinBase bool
}

// FetchSpendJournal attempts to retrieve the spend journal, or the set of
// outputs spent for the target block. This provides a view of all the outputs
// that will be consumed once the target block is connected to the end of the
// main chain.
//
// This function is safe for concurrent access.
func (b *BlockChain) FetchSpendJournal(targetBlock *btcutil.Block) ([]SpentTxOut, error) {
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	var spendEntries []SpentTxOut
	err := b.db.View(func(dbTx database.Tx) error {
		var err error

		spendEntries, err = FetchSpendJournalInTx(dbTx, targetBlock)
		return err
	})
	if err != nil {
		return nil, err
	}

	return spendEntries, nil
}

// spentTxOutHeaderCode returns the calculated header code to be used when
// serializing the provided stxo entry.
func spentTxOutHeaderCode(stxo *SpentTxOut) uint64 {
	// As described in the serialization format comments, the header code
	// encodes the height shifted over one bit and the coinbase flag in the
	// lowest bit.
	headerCode := uint64(stxo.Height) << 1
	if stxo.IsCoinBase {
		headerCode |= 0x01
	}

	return headerCode
}

// spentTxOutSerializeSize returns the number of bytes it would take to
// serialize the passed stxo according to the format described above.
func spentTxOutSerializeSize(stxo *SpentTxOut) int {
	size := serializeSizeVLQ(spentTxOutHeaderCode(stxo))
	if stxo.Height > 0 {
		// The legacy v1 spend journal format conditionally tracked the
		// containing transaction version when the height was non-zero,
		// so this is required for backwards compat.
		size += serializeSizeVLQ(0)
	}
	return size + compressedTxOutSize(uint64(stxo.Amount), stxo.PkScript)
}

// putSpentTxOut serializes the passed stxo according to the format described
// above directly into the passed target byte slice.  The target byte slice must
// be at least large enough to handle the number of bytes returned by the
// SpentTxOutSerializeSize function or it will panic.
func putSpentTxOut(target []byte, stxo *SpentTxOut) int {
	headerCode := spentTxOutHeaderCode(stxo)
	offset := putVLQ(target, headerCode)
	if stxo.Height > 0 {
		// The legacy v1 spend journal format conditionally tracked the
		// containing transaction version when the height was non-zero,
		// so this is required for backwards compat.
		offset += putVLQ(target[offset:], 0)
	}
	return offset + putCompressedTxOut(target[offset:], uint64(stxo.Amount),
		stxo.PkScript)
}

// decodeSpentTxOut decodes the passed serialized stxo entry, possibly followed
// by other data, into the passed stxo struct.  It returns the number of bytes
// read.
func decodeSpentTxOut(serialized []byte, stxo *SpentTxOut) (int, error) {
	// Ensure there are bytes to decode.
	if len(serialized) == 0 {
		return 0, errDeserialize("no serialized bytes")
	}

	// Deserialize the header code.
	code, offset := deserializeVLQ(serialized)
	if offset == 0 || code > math.MaxUint32 || offset >= len(serialized) {
		return offset, errDeserialize("unexpected end of data after " +
			"header code")
	}

	// Decode the header code.
	//
	// Bit 0 indicates containing transaction is a coinbase.
	// Bits 1-x encode height of containing transaction.
	stxo.IsCoinBase = code&0x01 != 0
	stxo.Height = int32(code >> 1)
	if stxo.Height > 0 {
		// The legacy v1 spend journal format conditionally tracked the
		// containing transaction version when the height was non-zero,
		// so this is required for backwards compat.
		_, bytesRead := deserializeVLQ(serialized[offset:])
		offset += bytesRead
		if bytesRead == 0 || offset >= len(serialized) {
			return offset, errDeserialize("unexpected end of data " +
				"after reserved")
		}
	}

	// Decode the compressed txout.
	amount, pkScript, bytesRead, err := decodeCompressedTxOut(
		serialized[offset:])
	offset += bytesRead
	if err != nil {
		return offset, errDeserialize(fmt.Sprintf("unable to decode "+
			"txout: %v", err))
	}
	stxo.Amount = int64(amount)
	stxo.PkScript = pkScript
	return offset, nil
}

// deserializeSpendJournalEntry decodes the passed serialized byte slice into a
// slice of spent txouts according to the format described in detail above.
//
// Since the serialization format is not self describing, as noted in the
// format comments, this function also requires the transactions that spend the
// txouts.
func deserializeSpendJournalEntry(serialized []byte, txns []*wire.MsgTx) ([]SpentTxOut, error) {
	// Calculate the total number of stxos.
	var numStxos int
	for _, tx := range txns {
		numStxos += len(tx.TxIn)
	}

	// When a block has no spent txouts there is nothing to serialize.
	if len(serialized) == 0 {
		// Ensure the block actually has no stxos.  This should never
		// happen unless there is database corruption or an empty entry
		// erroneously made its way into the database.
		if numStxos != 0 {
			return nil, AssertError(fmt.Sprintf("mismatched spend "+
				"journal serialization - no serialization for "+
				"expected %d stxos", numStxos))
		}

		return nil, nil
	}

	// Loop backwards through all transactions so everything is read in
	// reverse order to match the serialization order.
	stxoIdx := numStxos - 1
	offset := 0
	stxos := make([]SpentTxOut, numStxos)
	for txIdx := len(txns) - 1; txIdx > -1; txIdx-- {
		tx := txns[txIdx]

		// Loop backwards through all of the transaction inputs and read
		// the associated stxo.
		for txInIdx := len(tx.TxIn) - 1; txInIdx > -1; txInIdx-- {
			txIn := tx.TxIn[txInIdx]
			stxo := &stxos[stxoIdx]
			stxoIdx--

			n, err := decodeSpentTxOut(serialized[offset:], stxo)
			offset += n
			if err != nil {
				return nil, errDeserialize(fmt.Sprintf("unable "+
					"to decode stxo for %v: %v",
					txIn.PreviousOutPoint, err))
			}
		}
	}

	if offset != len(serialized) {
		return nil, errDeserialize("trailing data after spent outputs")
	}
	return stxos, nil
}

// serializeSpendJournalEntry serializes all of the passed spent txouts into a
// single byte slice according to the format described in detail above.
func serializeSpendJournalEntry(stxos []SpentTxOut) []byte {
	if len(stxos) == 0 {
		return nil
	}

	// Calculate the size needed to serialize the entire journal entry.
	var size int
	for i := range stxos {
		size += spentTxOutSerializeSize(&stxos[i])
	}
	serialized := make([]byte, size)

	// Serialize each individual stxo directly into the slice in reverse
	// order one after the other.
	var offset int
	for i := len(stxos) - 1; i > -1; i-- {
		offset += putSpentTxOut(serialized[offset:], &stxos[i])
	}

	return serialized
}

// A block with no spends has an empty journal entry. The table itself is
// mandatory even on a pruned node.
func dbSpendJournalBucket(dbTx database.Tx) (database.Bucket, error) {
	bucket := dbTx.Metadata().Bucket(spendJournalBucketName)
	if bucket == nil {
		return nil, corruptBlockIndex("missing spend journal bucket")
	}
	return bucket, nil
}

// FetchSpendJournalInTx returns the outputs spent by a stored block in
// input order. Index checks can read the block, journal and index rows
// from the same database snapshot. The caller owns the transaction.
//
// NOTE: Legacy entries will not have the coinbase flag or height set unless it
// was the final output spend in the containing transaction.  It is up to the
// caller to handle this properly by looking the information up in the utxo set.
func FetchSpendJournalInTx(dbTx database.Tx, block *btcutil.Block) ([]SpentTxOut, error) {
	if block == nil || block.MsgBlock() == nil || len(block.MsgBlock().Transactions) == 0 {
		return nil, fmt.Errorf("spend journal lookup requires a block with transactions")
	}
	spendBucket, err := dbSpendJournalBucket(dbTx)
	if err != nil {
		return nil, err
	}
	// Exclude the coinbase transaction since it can't spend anything.
	serialized := spendBucket.Get(block.Hash()[:])
	blockTxns := block.MsgBlock().Transactions[1:]
	stxos, err := deserializeSpendJournalEntry(serialized, blockTxns)
	if err != nil {
		// Ensure any deserialization errors are returned as database
		// corruption errors.
		if isDeserializeErr(err) {
			return nil, database.Error{
				ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("corrupt spend "+
					"information for %v: %v", block.Hash(),
					err),
			}
		}

		return nil, err
	}

	return stxos, nil
}

// Only a retained active block is guaranteed to have rollback data. A
// missing entry for a block with spends is a storage error in this case.
// Side chains and pruned history can legitimately lack that data.
func activeSpendJournal(tx database.Tx, block *btcutil.Block) ([]SpentTxOut, error) {
	stxos, err := FetchSpendJournalInTx(tx, block)
	if _, missing := err.(AssertError); missing {
		return nil, database.Error{
			ErrorCode: database.ErrCorruption,
			Description: fmt.Sprintf("missing spend journal for active block %s at height %d",
				block.Hash(), block.Height()),
			Err: err,
		}
	}
	return stxos, err
}

// fetchBlockWithJournal reads a retained active block, its mappings and
// rollback data from one snapshot. Replay and detach can both promote
// this block to a durable checkpoint before reaching their final tip.
func fetchBlockWithJournal(db database.DB, node *blockNode) (*btcutil.Block, []SpentTxOut, error) {
	var block *btcutil.Block
	var spent []SpentTxOut
	err := db.View(func(tx database.Tx) error {
		if err := checkBestMappings(tx, node.hash, node.height); err != nil {
			return err
		}
		var err error
		block, err = dbFetchBlockByNode(tx, node)
		if err != nil {
			return err
		}
		spent, err = activeSpendJournal(tx, block)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return block, spent, nil
}

// dbPutSpendJournalEntry uses an existing database transaction to update the
// spend journal entry for the given block hash using the provided slice of
// spent txouts.   The spent txouts slice must contain an entry for every txout
// the transactions in the block spend in the order they are spent.
func dbPutSpendJournalEntry(dbTx database.Tx, blockHash *chainhash.Hash, stxos []SpentTxOut) error {
	spendBucket, err := dbSpendJournalBucket(dbTx)
	if err != nil {
		return err
	}
	serialized := serializeSpendJournalEntry(stxos)
	return spendBucket.Put(blockHash[:], serialized)
}

// dbRemoveSpendJournalEntry uses an existing database transaction to remove the
// spend journal entry for the passed block hash.
func dbRemoveSpendJournalEntry(dbTx database.Tx, blockHash *chainhash.Hash) error {
	spendBucket, err := dbSpendJournalBucket(dbTx)
	if err != nil {
		return err
	}
	return spendBucket.Delete(blockHash[:])
}

// dbPruneSpendJournalEntry uses an existing database transaction to remove all
// the spend journal entries for the pruned blocks.
func dbPruneSpendJournalEntry(dbTx database.Tx, blockHashes []chainhash.Hash) error {
	spendBucket, err := dbSpendJournalBucket(dbTx)
	if err != nil {
		return err
	}

	for _, blockHash := range blockHashes {
		err := spendBucket.Delete(blockHash[:])
		if err != nil {
			return err
		}
	}

	return nil
}

// -----------------------------------------------------------------------------
// The unspent transaction output (utxo) set consists of an entry for each
// unspent output using a format that is optimized to reduce space using domain
// specific compression algorithms.  This format is a slightly modified version
// of the format used in Bitcoin Core.
//
// Each entry is keyed by an outpoint as specified below.  It is important to
// note that the key encoding uses a VLQ, which employs an MSB encoding so
// iteration of utxos when doing byte-wise comparisons will produce them in
// order.
//
// The serialized key format is:
//   <hash><output index>
//
//   Field                Type             Size
//   hash                 chainhash.Hash   chainhash.HashSize
//   output index         VLQ              variable
//
// The serialized value format is:
//
//   <header code><compressed txout>
//
//   Field                Type     Size
//   header code          VLQ      variable
//   compressed txout
//     compressed amount  VLQ      variable
//     compressed script  []byte   variable
//
// The serialized header code format is:
//   bit 0 - containing transaction is a coinbase
//   bits 1-x - height of the block that contains the unspent txout
//
// Example 1:
// From tx in main blockchain:
// Blk 1, 0e3e2357e806b6cdb1f70b54c3a3a17b6714ee1f0e68bebb44a74b1efd512098:0
//
//    03320496b538e853519c726a2c91e61ec11600ae1390813a627c66fb8be7947be63c52
//    <><------------------------------------------------------------------>
//     |                                          |
//   header code                         compressed txout
//
//  - header code: 0x03 (coinbase, height 1)
//  - compressed txout:
//    - 0x32: VLQ-encoded compressed amount for 5000000000 (50 BTC)
//    - 0x04: special script type pay-to-pubkey
//    - 0x96...52: x-coordinate of the pubkey
//
// Example 2:
// From tx in main blockchain:
// Blk 113931, 4a16969aa4764dd7507fc1de7f0baa4850a246de90c45e59a3207f9a26b5036f:2
//
//    8cf316800900b8025be1b3efc63b0ad48e7f9f10e87544528d58
//    <----><------------------------------------------>
//      |                             |
//   header code             compressed txout
//
//  - header code: 0x8cf316 (not coinbase, height 113931)
//  - compressed txout:
//    - 0x8009: VLQ-encoded compressed amount for 15000000 (0.15 BTC)
//    - 0x00: special script type pay-to-pubkey-hash
//    - 0xb8...58: pubkey hash
//
// Example 3:
// From tx in main blockchain:
// Blk 338156, 1b02d1c8cfef60a189017b9a420c682cf4a0028175f2f563209e4ff61c8c3620:22
//
//    a8a2588ba5b9e763011dd46a006572d820e448e12d2bbb38640bc718e6
//    <----><-------------------------------------------------->
//      |                             |
//   header code             compressed txout
//
//  - header code: 0xa8a258 (not coinbase, height 338156)
//  - compressed txout:
//    - 0x8ba5b9e763: VLQ-encoded compressed amount for 366875659 (3.66875659 BTC)
//    - 0x01: special script type pay-to-script-hash
//    - 0x1d...e6: script hash
// -----------------------------------------------------------------------------

// maxUint32VLQSerializeSize is the maximum number of bytes a max uint32 takes
// to serialize as a VLQ.
var maxUint32VLQSerializeSize = serializeSizeVLQ(1<<32 - 1)

// outpointKeyPool defines a concurrent safe free list of byte slices used to
// provide temporary buffers for outpoint database keys.
var outpointKeyPool = sync.Pool{
	New: func() interface{} {
		b := make([]byte, chainhash.HashSize+maxUint32VLQSerializeSize)
		return &b // Pointer to slice to avoid boxing alloc.
	},
}

// outpointKey returns a key suitable for use as a database key in the utxo set
// while making use of a free list.  A new buffer is allocated if there are not
// already any available on the free list.  The returned byte slice should be
// returned to the free list by using the recycleOutpointKey function when the
// caller is done with it _unless_ the slice will need to live for longer than
// the caller can calculate such as when used to write to the database.
func outpointKey(outpoint wire.OutPoint) *[]byte {
	// A VLQ employs an MSB encoding, so they are useful not only to reduce
	// the amount of storage space, but also so iteration of utxos when
	// doing byte-wise comparisons will produce them in order.
	key := outpointKeyPool.Get().(*[]byte)
	idx := uint64(outpoint.Index)
	*key = (*key)[:chainhash.HashSize+serializeSizeVLQ(idx)]
	copy(*key, outpoint.Hash[:])
	putVLQ((*key)[chainhash.HashSize:], idx)
	return key
}

// recycleOutpointKey puts the provided byte slice, which should have been
// obtained via the outpointKey function, back on the free list.
func recycleOutpointKey(key *[]byte) {
	outpointKeyPool.Put(key)
}

// utxoEntryHeaderCode returns the calculated header code to be used when
// serializing the provided utxo entry.
func utxoEntryHeaderCode(entry *UtxoEntry) (uint64, error) {
	if entry.IsSpent() {
		return 0, AssertError("attempt to serialize spent utxo header")
	}

	// As described in the serialization format comments, the header code
	// encodes the height shifted over one bit and the coinbase flag in the
	// lowest bit.
	headerCode := uint64(entry.BlockHeight()) << 1
	if entry.IsCoinBase() {
		headerCode |= 0x01
	}

	return headerCode, nil
}

// serializeUtxoEntry returns the entry serialized to a format that is suitable
// for long-term storage.  The format is described in detail above.
func serializeUtxoEntry(entry *UtxoEntry) ([]byte, error) {
	// Spent outputs have no serialization.
	if entry.IsSpent() {
		return nil, nil
	}

	// Encode the header code.
	headerCode, err := utxoEntryHeaderCode(entry)
	if err != nil {
		return nil, err
	}

	// Calculate the size needed to serialize the entry.
	size := serializeSizeVLQ(headerCode) +
		compressedTxOutSize(uint64(entry.Amount()), entry.PkScript())

	// Serialize the header code followed by the compressed unspent
	// transaction output.
	serialized := make([]byte, size)
	offset := putVLQ(serialized, headerCode)
	offset += putCompressedTxOut(serialized[offset:], uint64(entry.Amount()),
		entry.PkScript())

	return serialized, nil
}

// deserializeUtxoEntry decodes a utxo entry from the passed serialized byte
// slice into a new UtxoEntry using a format that is suitable for long-term
// storage.  The format is described in detail above.
func deserializeUtxoEntry(serialized []byte) (*UtxoEntry, error) {
	// Deserialize the header code.
	code, offset := deserializeVLQ(serialized)
	if offset == 0 || code > math.MaxUint32 || offset >= len(serialized) {
		return nil, errDeserialize("unexpected end of data after header")
	}

	// Decode the header code.
	//
	// Bit 0 indicates whether the containing transaction is a coinbase.
	// Bits 1-x encode height of containing transaction.
	isCoinBase := code&0x01 != 0
	blockHeight := int32(code >> 1)

	// Decode the compressed unspent transaction output.
	amount, pkScript, n, err := decodeCompressedTxOut(serialized[offset:])
	if err != nil {
		return nil, errDeserialize(fmt.Sprintf("unable to decode "+
			"utxo: %v", err))
	}

	if offset+n != len(serialized) {
		return nil, errDeserialize("trailing data after unspent output")
	}

	entry := &UtxoEntry{
		amount:      int64(amount),
		pkScript:    pkScript,
		blockHeight: blockHeight,
		packedFlags: 0,
	}
	if isCoinBase {
		entry.packedFlags |= tfCoinBase
	}

	return entry, nil
}

// decodeUTXORow checks both halves of a cursor result before it can
// supply metadata to a legacy undo record or a full snapshot.
func decodeUTXORow(key, value []byte) (wire.OutPoint, *UtxoEntry, error) {
	if len(key) < chainhash.HashSize+1 || len(key) > chainhash.HashSize+5 {
		return wire.OutPoint{}, nil, database.Error{
			ErrorCode: database.ErrCorruption, Description: "invalid UTXO key length",
		}
	}
	suffix := key[chainhash.HashSize:]
	index, n := deserializeVLQ(suffix)
	if n != len(suffix) || suffix[n-1]&0x80 != 0 || index > uint64(^uint32(0)) {
		return wire.OutPoint{}, nil, database.Error{
			ErrorCode: database.ErrCorruption, Description: "invalid UTXO index encoding",
		}
	}
	op := wire.OutPoint{Index: uint32(index)}
	copy(op.Hash[:], key[:chainhash.HashSize])
	entry, err := decodeUTXOValue(op, value)
	if err != nil {
		return wire.OutPoint{}, nil, err
	}
	return op, entry, nil
}

// decodeUTXOValue classifies an unreadable stored output consistently for
// point lookups, cursor reads and recovery. This includes empty records.
func decodeUTXOValue(op wire.OutPoint, value []byte) (*UtxoEntry, error) {
	entry, err := deserializeUtxoEntry(value)
	if err != nil {
		return nil, database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: fmt.Sprintf("invalid UTXO %s", op),
			Err:         err,
		}
	}
	return entry, nil
}

// dbUtxoBucket distinguishes an unavailable table from an absent output.
// A flush must never advance its checkpoint without the table it describes.
func dbUtxoBucket(dbTx database.Tx) (database.Bucket, error) {
	bucket := dbTx.Metadata().Bucket(utxoSetBucketName)
	if bucket == nil {
		return nil, database.Error{ErrorCode: database.ErrCorruption, Description: "missing UTXO set bucket"}
	}
	return bucket, nil
}

// dbFetchUtxoEntryByHash attempts to find and fetch a utxo for the given hash.
// It uses a cursor and seek to try and do this as efficiently as possible.
//
// When there are no entries for the provided hash, both results are nil.
func dbFetchUtxoEntryByHash(dbTx database.Tx, hash *chainhash.Hash) (*UtxoEntry, error) {
	if sharedutxo.Active(dbTx) {
		return readShared(dbTx, wire.OutPoint{Hash: *hash}, true)
	}
	// Attempt to find an entry by seeking for the hash along with a zero
	// index.  Due to the fact the keys are serialized as <hash><index>,
	// where the index uses an MSB encoding, if there are any entries for
	// the hash at all, one will be found.
	bucket, err := dbUtxoBucket(dbTx)
	if err != nil {
		return nil, err
	}
	cursor := bucket.Cursor()
	key := outpointKey(wire.OutPoint{Hash: *hash, Index: 0})
	ok := cursor.Seek(*key)
	recycleOutpointKey(key)
	if !ok {
		return nil, nil
	}

	// An entry was found, but it could just be an entry with the next
	// highest hash after the requested one, so make sure the hashes
	// actually match.
	cursorKey := cursor.Key()
	if !bytes.HasPrefix(cursorKey, hash[:]) {
		return nil, nil
	}

	_, entry, err := decodeUTXORow(cursorKey, cursor.Value())
	return entry, err
}

// dbFetchUtxoEntry uses an existing database transaction to fetch the specified
// transaction output from the utxo set.
//
// When there is no entry for the provided output, nil will be returned for both
// the entry and the error.
func dbFetchUtxoEntry(dbTx database.Tx, utxoBucket database.Bucket,
	outpoint wire.OutPoint) (*UtxoEntry, error) {

	if sharedutxo.Active(dbTx) {
		return readShared(dbTx, outpoint, false)
	}
	// Fetch the unspent transaction output information for the passed
	// transaction output.  Return now when there is no entry.
	key := outpointKey(outpoint)
	serializedUtxo := utxoBucket.Get(*key)
	recycleOutpointKey(key)
	if serializedUtxo == nil {
		return nil, nil
	}

	return decodeUTXOValue(outpoint, serializedUtxo)
}

// dbPutUtxoView uses an existing database transaction to update the utxo set
// in the database based on the provided utxo view contents and state.  In
// particular, only the entries that have been marked as modified are written
// to the database.
func dbPutUtxoView(dbTx database.Tx, view *UtxoViewpoint) error {
	if sharedutxo.Active(dbTx) {
		return AssertError("cannot flush a shared view to the legacy bucket")
	}
	// Return early if the view is nil.
	if view == nil {
		return nil
	}

	utxoBucket, err := dbUtxoBucket(dbTx)
	if err != nil {
		return err
	}
	for outpoint, entry := range view.entries {
		// No need to update the database if the entry was not modified.
		if entry == nil || !entry.isModified() {
			continue
		}

		// Remove the utxo entry if it is spent.
		if entry.IsSpent() {
			err := dbDeleteUtxoEntry(utxoBucket, outpoint)
			if err != nil {
				return err
			}
		} else {
			err := dbPutUtxoEntry(utxoBucket, outpoint, entry)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// dbDeleteUtxoEntry uses an existing database transaction to delete the utxo
// entry from the database.
func dbDeleteUtxoEntry(utxoBucket database.Bucket, outpoint wire.OutPoint) error {
	key := outpointKey(outpoint)
	err := utxoBucket.Delete(*key)
	recycleOutpointKey(key)
	return err
}

// dbPutUtxoEntry uses an existing database transaction to update the utxo entry
// in the database.
func dbPutUtxoEntry(utxoBucket database.Bucket, outpoint wire.OutPoint,
	entry *UtxoEntry) error {

	if entry == nil || entry.IsSpent() {
		return AssertError("trying to store nil or spent entry")
	}

	// Serialize and store the utxo entry.
	serialized, err := serializeUtxoEntry(entry)
	if err != nil {
		return err
	}
	key := outpointKey(outpoint)
	err = utxoBucket.Put(*key, serialized)
	if err != nil {
		return err
	}

	// NOTE: The key is intentionally not recycled here since the
	// database interface contract prohibits modifications.  It will
	// be garbage collected normally when the database is done with
	// it.
	return nil
}

// -----------------------------------------------------------------------------
// The block index consists of two buckets with an entry for every block in the
// main chain.  One bucket is for the hash to height mapping and the other is
// for the height to hash mapping.
//
// The serialized format for values in the hash to height bucket is:
//   <height>
//
//   Field      Type     Size
//   height     uint32   4 bytes
//
// The serialized format for values in the height to hash bucket is:
//   <hash>
//
//   Field      Type             Size
//   hash       chainhash.Hash   chainhash.HashSize
// -----------------------------------------------------------------------------

// Check both directions before changing either mapping.
func blockMappingBuckets(dbTx database.Tx) (database.Bucket, database.Bucket, error) {
	meta := dbTx.Metadata()
	hashes := meta.Bucket(hashIndexBucketName)
	if hashes == nil {
		return nil, nil, corruptBlockIndex("missing block hash index")
	}
	heights := meta.Bucket(heightIndexBucketName)
	if heights == nil {
		return nil, nil, corruptBlockIndex("missing block height index")
	}
	return hashes, heights, nil
}

// dbPutBlockIndex uses an existing database transaction to update or add the
// block index entries for the hash to height and height to hash mappings for
// the provided values.
func dbPutBlockIndex(dbTx database.Tx, hash *chainhash.Hash, height int32) error {
	// Serialize the height for use in the index entries.
	var serializedHeight [4]byte
	byteOrder.PutUint32(serializedHeight[:], uint32(height))

	// Add the block hash to height mapping to the index.
	hashIndex, heightIndex, err := blockMappingBuckets(dbTx)
	if err != nil {
		return err
	}
	if err := hashIndex.Put(hash[:], serializedHeight[:]); err != nil {
		return err
	}

	// Add the block height to hash mapping to the index.
	return heightIndex.Put(serializedHeight[:], hash[:])
}

// dbRemoveBlockIndex uses an existing database transaction remove block index
// entries from the hash to height and height to hash mappings for the provided
// values.
func dbRemoveBlockIndex(dbTx database.Tx, hash *chainhash.Hash, height int32) error {
	// Remove the block hash to height mapping.
	hashIndex, heightIndex, err := blockMappingBuckets(dbTx)
	if err != nil {
		return err
	}
	if err := hashIndex.Delete(hash[:]); err != nil {
		return err
	}

	// Remove the block height to hash mapping.
	var serializedHeight [4]byte
	byteOrder.PutUint32(serializedHeight[:], uint32(height))
	return heightIndex.Delete(serializedHeight[:])
}

func corruptBlockIndex(format string, args ...interface{}) error {
	return database.Error{
		ErrorCode:   database.ErrCorruption,
		Description: fmt.Sprintf(format, args...),
	}
}

// dbFetchHeightByHash uses an existing database transaction to retrieve the
// height for the provided hash from the index.
func dbFetchHeightByHash(dbTx database.Tx, hash *chainhash.Hash) (int32, error) {
	meta := dbTx.Metadata()
	hashIndex := meta.Bucket(hashIndexBucketName)
	if hashIndex == nil {
		return 0, corruptBlockIndex("missing block hash index")
	}
	serializedHeight := hashIndex.Get(hash[:])
	if serializedHeight == nil {
		str := fmt.Sprintf("block %s is not in the main chain", hash)
		return 0, errNotInMainChain(str)
	}

	if len(serializedHeight) != 4 || byteOrder.Uint32(serializedHeight) > math.MaxInt32 {
		return 0, corruptBlockIndex("invalid height for block %s", hash)
	}
	return int32(byteOrder.Uint32(serializedHeight)), nil
}

// dbFetchHashByHeight uses an existing database transaction to retrieve the
// hash for the provided height from the index.
func dbFetchHashByHeight(dbTx database.Tx, height int32) (*chainhash.Hash, error) {
	var serializedHeight [4]byte
	byteOrder.PutUint32(serializedHeight[:], uint32(height))

	meta := dbTx.Metadata()
	heightIndex := meta.Bucket(heightIndexBucketName)
	if heightIndex == nil {
		return nil, corruptBlockIndex("missing block height index")
	}
	hashBytes := heightIndex.Get(serializedHeight[:])
	if hashBytes == nil {
		str := fmt.Sprintf("no block at height %d exists", height)
		return nil, errNotInMainChain(str)
	}

	if len(hashBytes) != chainhash.HashSize {
		return nil, corruptBlockIndex("invalid block hash at height %d", height)
	}
	var hash chainhash.Hash
	copy(hash[:], hashBytes)
	return &hash, nil
}

// dbFetchIndexedHash checks both directions before an offline reader
// relies on a height. The forward row alone can survive a partial restore.
func dbFetchIndexedHash(tx database.Tx, height int32) (*chainhash.Hash, error) {
	hash, err := dbFetchHashByHeight(tx, height)
	if err != nil {
		return nil, err
	}
	back, err := dbFetchHeightByHash(tx, hash)
	if IsNotInMainChainErr(err) {
		return nil, corruptBlockIndex("missing height for active block %s at %d", hash, height)
	}
	if err != nil {
		return nil, err
	}
	if back != height {
		return nil, corruptBlockIndex("active block %s at height %d maps back to %d", hash, height, back)
	}
	return hash, nil
}

// -----------------------------------------------------------------------------
// The best chain state consists of the best block hash and height, the total
// number of transactions up to and including those in the best block, and the
// accumulated work sum up to and including the best block.
//
// The serialized format is:
//
//   <block hash><block height><total txns><work sum length><work sum>
//
//   Field             Type             Size
//   block hash        chainhash.Hash   chainhash.HashSize
//   block height      uint32           4 bytes
//   total txns        uint64           8 bytes
//   work sum length   uint32           4 bytes
//   work sum          big.Int          work sum length
// -----------------------------------------------------------------------------

// bestChainState represents the data to be stored the database for the current
// best chain state.
type bestChainState struct {
	hash      chainhash.Hash
	height    uint32
	totalTxns uint64
	workSum   *big.Int
}

// serializeBestChainState returns the serialization of the passed block best
// chain state.  This is data to be stored in the chain state bucket.
func serializeBestChainState(state bestChainState) []byte {
	// Calculate the full size needed to serialize the chain state.
	workSumBytes := state.workSum.Bytes()
	workSumBytesLen := uint32(len(workSumBytes))
	serializedLen := chainhash.HashSize + 4 + 8 + 4 + workSumBytesLen

	// Serialize the chain state.
	serializedData := make([]byte, serializedLen)
	copy(serializedData[0:chainhash.HashSize], state.hash[:])
	offset := uint32(chainhash.HashSize)
	byteOrder.PutUint32(serializedData[offset:], state.height)
	offset += 4
	byteOrder.PutUint64(serializedData[offset:], state.totalTxns)
	offset += 8
	byteOrder.PutUint32(serializedData[offset:], workSumBytesLen)
	offset += 4
	copy(serializedData[offset:], workSumBytes)
	return serializedData
}

// deserializeBestChainState deserializes the passed serialized best chain
// state.  This is data stored in the chain state bucket and is updated after
// every block is connected or disconnected form the main chain.
// block.
func deserializeBestChainState(serializedData []byte) (bestChainState, error) {
	// Ensure the serialized data has enough bytes to properly deserialize
	// the hash, height, total transactions, and work sum length.
	if len(serializedData) < chainhash.HashSize+16 {
		return bestChainState{}, database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: "corrupt best chain state",
		}
	}

	state := bestChainState{}
	copy(state.hash[:], serializedData[0:chainhash.HashSize])
	offset := uint32(chainhash.HashSize)
	state.height = byteOrder.Uint32(serializedData[offset : offset+4])
	offset += 4
	state.totalTxns = byteOrder.Uint64(serializedData[offset : offset+8])
	offset += 8
	workSumBytesLen := byteOrder.Uint32(serializedData[offset : offset+4])
	offset += 4

	// The height must fit the node representation and this is a single
	// record, so the declared work sum must end exactly at the boundary.
	if state.height > math.MaxInt32 || uint64(len(serializedData[offset:])) != uint64(workSumBytesLen) {
		return bestChainState{}, database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: "corrupt best chain state",
		}
	}
	workSumBytes := serializedData[offset:]
	state.workSum = new(big.Int).SetBytes(workSumBytes)

	return state, nil
}

// dbPutBestState uses an existing database transaction to update the best chain
// state with the given parameters.
func dbPutBestState(dbTx database.Tx, snapshot *BestState, workSum *big.Int) error {
	// Serialize the current best chain state.
	serializedData := serializeBestChainState(bestChainState{
		hash:      snapshot.Hash,
		height:    uint32(snapshot.Height),
		totalTxns: snapshot.TotalTxns,
		workSum:   workSum,
	})

	// Store the current best chain state into the database.
	return dbTx.Metadata().Put(chainStateKeyName, serializedData)
}

// dbPutUtxoStateConsistency uses an existing database transaction to
// update the utxo state consistency status with the given parameters.
func dbPutUtxoStateConsistency(dbTx database.Tx, hash *chainhash.Hash) error {
	// Store the utxo state consistency status into the database.
	return dbTx.Metadata().Put(utxoStateConsistencyKeyName, hash[:])
}

// readUtxoCheckpoint distinguishes legacy databases without a marker from
// incomplete restores containing a marker of the wrong length.
func readUtxoCheckpoint(tx database.Tx) (*chainhash.Hash, error) {
	raw := tx.Metadata().Get(utxoStateConsistencyKeyName)
	if raw == nil {
		return nil, nil
	}
	hash, err := chainhash.NewHash(raw)
	if err != nil {
		return nil, corruptBlockIndex("corrupt UTXO state consistency hash length %d", len(raw))
	}
	return hash, nil
}

// dbFetchUtxoStateConsistency uses an existing database transaction to retrieve
// the utxo state consistency status from the database.  The code is 0 when
// nothing was found.
func dbFetchUtxoStateConsistency(dbTx database.Tx) []byte {
	// Fetch the serialized data from the database.
	statusBytes := dbTx.Metadata().Get(utxoStateConsistencyKeyName)
	if statusBytes != nil {
		result := make([]byte, len(statusBytes))
		copy(result, statusBytes)
		return result
	}

	return nil
}

// createChainState initializes both the database and the chain state to the
// genesis block.  This includes creating the necessary buckets and inserting
// the genesis block, so it must only be called on an uninitialized database.
func (b *BlockChain) createChainState(interrupt <-chan struct{}) error {
	// Prepare genesis state privately until its database transaction commits.
	genesisBlock := btcutil.NewBlock(b.chainParams.GenesisBlock)
	genesisBlock.SetHeight(0)
	header := &genesisBlock.MsgBlock().Header
	node := newBlockNode(header, nil)
	node.status = statusDataStored | statusValid

	// Initialize the state related to the best block.  Since it is the
	// genesis block, use its timestamp for the median time.
	numTxns := uint64(len(genesisBlock.MsgBlock().Transactions))
	blockSize := uint64(genesisBlock.MsgBlock().SerializeSize())
	blockWeight := uint64(GetBlockWeight(genesisBlock))
	snapshot := newBestState(node, blockSize, blockWeight, numTxns,
		numTxns, time.Unix(node.timestamp, 0))

	// Create the initial database chain state including creating the
	// necessary index buckets and inserting the genesis block.
	err := b.db.Update(func(dbTx database.Tx) error {
		if interruptRequested(interrupt) {
			return ErrInterruptRequested
		}
		meta := dbTx.Metadata()

		// Create the bucket that houses the block index data.
		_, err := meta.CreateBucket(blockIndexBucketName)
		if err != nil {
			return err
		}

		// Create the bucket that houses the chain block hash to height
		// index.
		_, err = meta.CreateBucket(hashIndexBucketName)
		if err != nil {
			return err
		}

		// Create the bucket that houses the chain block height to hash
		// index.
		_, err = meta.CreateBucket(heightIndexBucketName)
		if err != nil {
			return err
		}

		// Create the bucket that houses the spend journal data and
		// store its version.
		_, err = meta.CreateBucket(spendJournalBucketName)
		if err != nil {
			return err
		}
		err = dbPutVersion(dbTx, spendJournalVersionKeyName,
			latestSpendJournalBucketVersion)
		if err != nil {
			return err
		}

		// Create the bucket that houses the utxo set and store its
		// version.  Note that the genesis block coinbase transaction is
		// intentionally not inserted here since it is not spendable by
		// consensus rules.
		_, err = meta.CreateBucket(utxoSetBucketName)
		if err != nil {
			return err
		}
		err = dbPutVersion(dbTx, utxoSetVersionKeyName,
			latestUtxoSetBucketVersion)
		if err != nil {
			return err
		}

		// Save the genesis block to the block index database.
		err = dbStoreBlockNode(dbTx, node)
		if err != nil {
			return err
		}

		// Add the genesis block hash to height and height to hash
		// mappings to the index.
		err = dbPutBlockIndex(dbTx, &node.hash, node.height)
		if err != nil {
			return err
		}

		// Store the current best chain state into the database.
		err = dbPutBestState(dbTx, snapshot, node.workSum)
		if err != nil {
			return err
		}

		// The empty UTXO table already represents the genesis state.
		// Publish its first checkpoint with the block and the tip.
		if err := dbPutUtxoStateConsistency(dbTx, &node.hash); err != nil {
			return err
		}
		if err := dbStoreBlock(dbTx, genesisBlock); err != nil {
			return err
		}
		if interruptRequested(interrupt) {
			return ErrInterruptRequested
		}
		return nil
	})
	if err != nil {
		return err
	}
	b.index.addNode(node)
	b.bestChain.SetTip(node)
	b.stateSnapshot = snapshot
	return nil
}

// checkTransactionTotal bounds a stored cumulative count using the block
// already in hand. Every earlier block has at least one transaction and
// every transaction has at least one output. At genesis the count is exact.
func checkTransactionTotal(block *btcutil.Block, total uint64) error {
	height := uint64(block.Height())
	count := uint64(len(block.MsgBlock().Transactions))
	if total < height+count || total > height*MaxOutputsPerBlock+count {
		return corruptBlockIndex("transaction total %d disagrees with block %s at height %d",
			total, block.Hash(), height)
	}
	return nil
}

// checkBestMappings verifies both directions of the active chain index
// before using the block as a recovery point.
func checkBestMappings(dbTx database.Tx, hash chainhash.Hash, height int32) error {
	indexedHash, err := dbFetchIndexedHash(dbTx, height)
	if IsNotInMainChainErr(err) {
		return corruptBlockIndex("missing hash for best block at height %d", height)
	}
	if err != nil {
		return fmt.Errorf("read best block hash: %w", err)
	}
	if *indexedHash != hash {
		return corruptBlockIndex("best block mappings disagree at height %d", height)
	}
	return nil
}

// initChainState attempts to load and initialize the chain state from the
// database.  When the db does not yet contain any chain state, both it and the
// chain state are initialized to the genesis block.
func (b *BlockChain) initChainState(interrupt <-chan struct{}) error {
	if interruptRequested(interrupt) {
		return ErrInterruptRequested
	}
	// Determine the state of the chain database. We may need to initialize
	// everything from scratch or upgrade certain buckets.
	var initialized, hasBlockIndex bool
	err := b.db.View(func(dbTx database.Tx) error {
		// Check both formats before creating, migrating or repairing
		// chain records. Legacy journals have no version marker.
		version, err := dbFetchVersion(dbTx, spendJournalVersionKeyName)
		if err != nil {
			return err
		}
		if version > latestSpendJournalBucketVersion {
			return database.Error{ErrorCode: database.ErrInvalid,
				Description: fmt.Sprintf("unsupported spend journal version %d", version)}
		}
		if _, err := dbUtxoVersion(dbTx); err != nil {
			return err
		}
		initialized = dbTx.Metadata().Get(chainStateKeyName) != nil
		if sharedutxo.Active(dbTx) {
			if err := b.checkSharedInit(dbTx, initialized); err != nil {
				return err
			}
		}
		hasBlockIndex = dbTx.Metadata().Bucket(blockIndexBucketName) != nil
		if !initialized && HasChainState(dbTx) {
			return corruptBlockIndex("missing best chain record for existing chain data")
		}
		if initialized {
			_, err := dbSpendJournalBucket(dbTx)
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}

	if interruptRequested(interrupt) {
		return ErrInterruptRequested
	}
	if !initialized {
		// At this point the database has not already been initialized, so
		// initialize both it and the chain state to the genesis block.
		return b.createChainState(interrupt)
	}

	if !hasBlockIndex {
		err := migrateBlockIndex(b.db, b.chainParams.GenesisHash, interrupt)
		if err != nil {
			return fmt.Errorf("migrate block index: %w", err)
		}
	}

	// Attempt to load the chain state from the database.
	var repairWork bool
	repairs := make(branchUpdates)
	err = b.db.View(func(dbTx database.Tx) error {
		// Fetch the stored chain state from the database metadata.
		// When it doesn't exist, it means the database hasn't been
		// initialized for use with chain yet, so break out now to allow
		// that to happen under a writable database transaction.
		serializedData := dbTx.Metadata().Get(chainStateKeyName)
		log.Tracef("Serialized chain state: %x", serializedData)
		state, err := deserializeBestChainState(serializedData)
		if err != nil {
			return err
		}

		// Reconstruct the block index in height order.
		log.Infof("Loading block index...")

		blockIndexBucket := dbTx.Metadata().Bucket(blockIndexBucketName)

		if blockIndexBucket == nil {
			return corruptBlockIndex("missing block header index")
		}
		var lastNode *blockNode
		cursor := blockIndexBucket.Cursor()
		for ok := cursor.First(); ok; ok = cursor.Next() {
			if interruptRequested(interrupt) {
				return ErrInterruptRequested
			}
			header, status, err := deserializeBlockRow(cursor.Value())
			if err != nil {
				return err
			}

			// Determine the parent block node. Since we iterate block headers
			// in order of height, if the blocks are mostly linear there is a
			// very good chance the previous header processed is the parent.
			var parent *blockNode
			if lastNode == nil {
				blockHash := header.BlockHash()
				if !blockHash.IsEqual(b.chainParams.GenesisHash) {
					return corruptBlockIndex("expected genesis %s as first header, found %s",
						b.chainParams.GenesisHash, blockHash)
				}
			} else if header.PrevBlock == lastNode.hash {
				// Since we iterate block headers in order of height, if the
				// blocks are mostly linear there is a very good chance the
				// previous header processed is the parent.
				parent = lastNode
			} else {
				parent = b.index.LookupNode(&header.PrevBlock)
				if parent == nil {
					return corruptBlockIndex("missing parent %s for indexed block %s",
						header.PrevBlock, header.BlockHash())
				}
			}

			// Initialize the block node for the block, connect it,
			// and add it to the block index.
			node := new(blockNode)
			initBlockNode(node, header, parent)
			key := cursor.Key()
			if len(key) != 4+chainhash.HashSize ||
				binary.BigEndian.Uint32(key) != uint32(node.height) ||
				!bytes.Equal(key[4:], node.hash[:]) {
				return corruptBlockIndex("block header index key disagrees with block %s at height %d", node.hash, node.height)
			}
			node.status = status

			// A restored branch can predate propagation of its parent's
			// invalidation. Walk in height order so even a pending repair
			// is inherited by every descendant. Preserve independent
			// failures and publish all changes only after the active
			// chain has passed its consistency checks.
			if parent != nil && (parent.status.KnownInvalid() || repairs[parent].KnownInvalid()) {
				inherited := (status | statusInvalidAncestor) &^ statusValid
				if inherited != status {
					repairs[node] = inherited
				}
			}
			b.index.addNode(node)

			lastNode = node
		}

		// Set the best chain view to the stored best state.
		tip := b.index.LookupNode(&state.hash)
		if tip == nil {
			return corruptBlockIndex("missing chain tip %s in block index", state.hash)
		}
		if state.height != uint32(tip.height) || state.totalTxns < uint64(tip.height)+1 {
			return corruptBlockIndex("best chain record disagrees with indexed tip %s", tip.hash)
		}
		if err := checkBestMappings(dbTx, tip.hash, tip.height); err != nil {
			return err
		}
		if state.workSum.Cmp(tip.workSum) != 0 {
			// Earlier versions stored the work of the child being
			// disconnected. Only repair that specific legacy record.
			for _, child := range b.index.index {
				if interruptRequested(interrupt) {
					return ErrInterruptRequested
				}
				if child.parent == tip && child.workSum.Cmp(state.workSum) == 0 {
					repairWork = true
					break
				}
			}
			if !repairWork {
				return corruptBlockIndex("unexpected cumulative work at height %d", tip.height)
			}
		}

		block, err := dbFetchBlockByNode(dbTx, tip)
		if err != nil {
			return err
		}
		if err := checkTransactionTotal(block, state.totalTxns); err != nil {
			return err
		}
		// Check just the recovered tip before repairing records or
		// allowing new blocks to bury an unreadable rollback point.
		if _, err := activeSpendJournal(dbTx, block); err != nil {
			return err
		}
		b.bestChain.SetTip(tip)

		// As a final consistency check, we'll run through all the
		// nodes which are ancestors of the current chain tip, and mark
		// them as valid if they aren't already marked as such.  This
		// is a safe assumption as all the block before the current tip
		// are valid by definition.
		for iterNode := tip; iterNode != nil; iterNode = iterNode.parent {
			if interruptRequested(interrupt) {
				return ErrInterruptRequested
			}
			if iterNode.status.KnownInvalid() {
				return corruptBlockIndex("active block %s at height %d is marked invalid", iterNode.hash, iterNode.height)
			}
			// If this isn't already marked as valid in the index, then
			// we'll mark it as valid now to ensure consistency once
			// we're up and running.
			if !iterNode.status.KnownValid() {
				log.Infof("Block %v (height=%v) ancestor of "+
					"chain tip not marked as valid, "+
					"upgrading to valid for consistency",
					iterNode.hash, iterNode.height)

				repairs[iterNode] = iterNode.status | statusValid
			}
		}

		// Initialize the state related to the best block.
		blockSize := uint64(block.MsgBlock().SerializeSize())
		blockWeight := uint64(GetBlockWeight(block))
		numTxns := uint64(len(block.MsgBlock().Transactions))
		b.stateSnapshot = newBestState(tip, blockSize, blockWeight,
			numTxns, state.totalTxns, CalcPastMedianTime(tip))

		return nil
	})
	if err != nil {
		return err
	}

	if interruptRequested(interrupt) {
		return ErrInterruptRequested
	}
	if !repairWork && len(repairs) == 0 {
		return nil
	}

	// Older shutdowns could leave both a detached child's cumulative
	// work and missing validity flags. Publish the repair as a unit.
	err = b.db.Update(func(tx database.Tx) error {
		if interruptRequested(interrupt) {
			return ErrInterruptRequested
		}
		if repairWork {
			if err := dbPutBestState(tx, b.stateSnapshot, b.bestChain.Tip().workSum); err != nil {
				return err
			}
		}
		return repairs.storeInterruptible(tx, interrupt)
	})
	if err != nil {
		return fmt.Errorf("repair chain state at height %d: %w", b.stateSnapshot.Height, err)
	}
	repairs.publish(b.index)
	if repairWork {
		log.Infof("Repaired legacy disconnect work at height %d", b.stateSnapshot.Height)
	}
	return nil
}

// deserializeBlockRow parses a value in the block index bucket into a block
// header and block status bitfield.
func deserializeBlockRow(blockRow []byte) (*wire.BlockHeader, blockStatus, error) {
	if len(blockRow) != blockHdrSize+1 {
		return nil, statusNone, corruptBlockIndex("invalid block header row length %d", len(blockRow))
	}
	buffer := bytes.NewReader(blockRow)

	var header wire.BlockHeader
	err := header.Deserialize(buffer)
	if err != nil {
		return nil, statusNone, err
	}

	statusByte, err := buffer.ReadByte()
	if err != nil {
		return nil, statusNone, err
	}

	return &header, blockStatus(statusByte), nil
}

// dbFetchHeaderByHash uses an existing database transaction to retrieve the
// block header for the provided hash.
func dbFetchHeaderByHash(dbTx database.Tx, hash *chainhash.Hash) (*wire.BlockHeader, error) {
	headerBytes, err := dbTx.FetchBlockHeader(hash)
	if err != nil {
		return nil, err
	}

	var header wire.BlockHeader
	err = header.Deserialize(bytes.NewReader(headerBytes))
	if err != nil {
		return nil, err
	}

	return &header, nil
}

// dbFetchHeaderByHeight uses an existing database transaction to retrieve the
// block header for the provided height.
func dbFetchHeaderByHeight(dbTx database.Tx, height int32) (*wire.BlockHeader, error) {
	hash, err := dbFetchIndexedHash(dbTx, height)
	if err != nil {
		return nil, err
	}

	// Pruning removes block bodies but preserves blockheaderidx. A
	// pre-migration database may only have the original block files.
	var header *wire.BlockHeader
	if index := dbTx.Metadata().Bucket(blockIndexBucketName); index != nil {
		key := blockIndexKey(hash, uint32(height))
		var status blockStatus
		header, status, err = deserializeBlockRow(index.Get(key))
		if err == nil && status.KnownInvalid() {
			return nil, corruptBlockIndex("invalid active block at height %d", height)
		}
	} else {
		header, err = dbFetchHeaderByHash(dbTx, hash)
	}
	if err != nil {
		return nil, err
	}
	if header.BlockHash() != *hash {
		return nil, corruptBlockIndex("block header does not match height index at %d", height)
	}
	return header, nil
}

// dbFetchBlockByNode uses an existing database transaction to retrieve the
// raw block for the provided node, deserialize it, and return a btcutil.Block
// with the height set.
func dbFetchBlockByNode(dbTx database.Tx, node *blockNode) (*btcutil.Block, error) {
	// Load the raw block bytes from the database.
	blockBytes, err := dbTx.FetchBlock(&node.hash)
	if err != nil {
		return nil, err
	}

	// The bytes are borrowed until the transaction ends. The reader
	// constructor does not cache them on the block or its transactions.
	r := bytes.NewReader(blockBytes)
	block, err := btcutil.NewBlockFromReader(r)
	if err != nil {
		return nil, database.Error{
			ErrorCode: database.ErrCorruption,
			Description: fmt.Sprintf("cannot decode stored block %s at height %d: %v",
				node.hash, node.height, err),
			Err: err,
		}
	}
	if *block.Hash() != node.hash {
		return nil, corruptBlockIndex("stored block hash mismatch at height %d: got %s, expected %s",
			node.height, block.Hash(), node.hash)
	}
	if r.Len() != 0 {
		return nil, corruptBlockIndex("trailing data in block %s at height %d", node.hash, node.height)
	}
	if len(block.MsgBlock().Transactions) == 0 {
		return nil, corruptBlockIndex("stored block %s at height %d has no transactions", node.hash, node.height)
	}
	block.SetHeight(node.height)

	return block, nil
}

// dbStoreBlockNode stores the block header and validation status to the block
// index bucket. This overwrites the current entry if there exists one.
func dbStoreBlockNode(dbTx database.Tx, node *blockNode) error {
	// Serialize block data to be stored.
	w := bytes.NewBuffer(make([]byte, 0, blockHdrSize+1))
	header := node.Header()
	err := header.Serialize(w)
	if err != nil {
		return err
	}
	err = w.WriteByte(byte(node.status))
	if err != nil {
		return err
	}
	value := w.Bytes()

	// Write block header data to block index bucket.
	blockIndexBucket := dbTx.Metadata().Bucket(blockIndexBucketName)
	if blockIndexBucket == nil {
		return corruptBlockIndex("missing block header index")
	}
	key := blockIndexKey(&node.hash, uint32(node.height))
	return blockIndexBucket.Put(key, value)
}

// dbStoreBlock stores the provided block in the database if it is not already
// there. The full block data is written to ffldb.
func dbStoreBlock(dbTx database.Tx, block *btcutil.Block) error {
	hasBlock, err := dbTx.HasBlock(block.Hash())
	if err != nil {
		return err
	}
	if hasBlock {
		return nil
	}
	return dbTx.StoreBlock(block)
}

// blockIndexKey generates the binary key for an entry in the block index
// bucket. The key is composed of the block height encoded as a big-endian
// 32-bit unsigned int followed by the 32 byte block hash.
func blockIndexKey(blockHash *chainhash.Hash, blockHeight uint32) []byte {
	indexKey := make([]byte, chainhash.HashSize+4)
	binary.BigEndian.PutUint32(indexKey[0:4], blockHeight)
	copy(indexKey[4:chainhash.HashSize+4], blockHash[:])
	return indexKey
}

// fetchBlockByNode returns an owned block only after the entire read
// succeeds, including any error reported while closing the snapshot.
func fetchBlockByNode(db database.DB, node *blockNode) (*btcutil.Block, error) {
	var block *btcutil.Block
	err := db.View(func(tx database.Tx) error {
		var err error
		block, err = dbFetchBlockByNode(tx, node)
		return err
	})
	if err != nil {
		return nil, err
	}
	return block, nil
}

// BlockByHeight returns the block at the given height in the main chain.
//
// This function is safe for concurrent access.
func (b *BlockChain) BlockByHeight(blockHeight int32) (*btcutil.Block, error) {
	// Lookup the block height in the best chain.
	node := b.bestChain.NodeByHeight(blockHeight)
	if node == nil {
		str := fmt.Sprintf("no block at height %d exists", blockHeight)
		return nil, errNotInMainChain(str)
	}

	return fetchBlockByNode(b.db, node)
}

// BlockByHash returns the block from the main chain with the given hash with
// the appropriate chain height set.
//
// This function is safe for concurrent access.
func (b *BlockChain) BlockByHash(hash *chainhash.Hash) (*btcutil.Block, error) {
	// Lookup the block hash in block index and ensure it is in the best
	// chain.
	node := b.index.LookupNode(hash)
	if node == nil || !b.bestChain.Contains(node) {
		str := fmt.Sprintf("block %s is not in the main chain", hash)
		return nil, errNotInMainChain(str)
	}

	return fetchBlockByNode(b.db, node)
}

// loadPruneHeight walks retained ancestors once on the first status
// query. Read the tip and block locations in the same DB snapshot, without
// holding the chain lock over a potentially long scan. Parent links are
// immutable. Later prunes update the height as part of block connection.
func (b *BlockChain) loadPruneHeight(cancelled func() bool) error {
	b.pruneLookup.Lock()
	defer b.pruneLookup.Unlock()
	if cancelled != nil && cancelled() {
		return ErrInterruptRequested
	}
	if b.pruneLoaded {
		return nil
	}

	var first int32
	err := b.db.View(func(tx database.Tx) error {
		pruned, err := tx.BeenPruned()
		if err != nil || !pruned {
			return err
		}
		best, err := bestSnapshotInTx(tx)
		if err != nil {
			return err
		}
		tip := b.index.LookupNode(&best.Hash)
		if tip == nil || tip.height != best.Height {
			return database.Error{ErrorCode: database.ErrCorruption, Description: "missing prune tip in block index"}
		}
		if err := checkBestMappings(tx, best.Hash, best.Height); err != nil {
			return err
		}
		for node := tip; node != nil; node = node.parent {
			if cancelled != nil && cancelled() {
				return ErrInterruptRequested
			}
			present, err := tx.HasBlock(&node.hash)
			if err != nil {
				return err
			}
			if !present {
				if node == tip {
					return database.Error{ErrorCode: database.ErrCorruption, Description: "missing best block in pruned database"}
				}
				first = node.height + 1
				break
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	// Disconnects require a retained parent. A concurrent prune can
	// advance this boundary while the read transaction is open.
	b.chainLock.Lock()
	defer b.chainLock.Unlock()
	if cancelled != nil && cancelled() {
		return ErrInterruptRequested
	}
	b.pruneHeight = max(b.pruneHeight, first)
	b.pruneLoaded = true
	return nil
}
