// Copyright (c) 2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"bytes"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

var (
	// indexTipsBucketName is the name of the db bucket used to house the
	// current tip of each index.
	indexTipsBucketName = []byte("idxtips")
)

// IndexState describes which optional history indexes have on-disk buckets.
// It does not imply that an index has caught up with the current tip.
type IndexState struct {
	TxIndex   bool
	AddrIndex bool
	CfIndex   bool
}

// InitializedIndexes reports index presence within the caller's transaction.
func InitializedIndexes(tx database.Tx) IndexState {
	meta := tx.Metadata()
	return IndexState{
		TxIndex:   meta.Bucket(txIndexKey) != nil,
		AddrIndex: meta.Bucket(addrIndexKey) != nil,
		CfIndex:   meta.Bucket(cfIndexParentBucketKey) != nil,
	}
}

// -----------------------------------------------------------------------------
// The index manager tracks the current tip of each index by using a parent
// bucket that contains an entry for index.
//
// The serialized format for an index tip is:
//
//   [<block hash><block height>],...
//
//   Field           Type             Size
//   block hash      chainhash.Hash   chainhash.HashSize
//   block height    uint32           4 bytes
// -----------------------------------------------------------------------------

// dbPutIndexerTip uses an existing database transaction to update or add the
// current tip for the given index to the provided values.
func dbPutIndexerTip(dbTx database.Tx, idxKey []byte, hash *chainhash.Hash, height int32) error {
	if hash == nil || height < -1 || (height == -1 && *hash != (chainhash.Hash{})) {
		return AssertError(fmt.Sprintf("inconsistent tip for index %q at height %d", idxKey, height))
	}
	serialized := make([]byte, chainhash.HashSize+4)
	copy(serialized, hash[:])
	byteOrder.PutUint32(serialized[chainhash.HashSize:], uint32(height))

	indexesBucket := dbTx.Metadata().Bucket(indexTipsBucketName)
	if indexesBucket == nil {
		return database.Error{ErrorCode: database.ErrCorruption, Description: "missing index tips bucket"}
	}
	return indexesBucket.Put(idxKey, serialized)
}

// dbFetchIndexerTip uses an existing database transaction to retrieve the
// hash and height of the current tip for the provided index.
func dbFetchIndexerTip(dbTx database.Tx, idxKey []byte) (*chainhash.Hash, int32, error) {
	indexesBucket := dbTx.Metadata().Bucket(indexTipsBucketName)
	if indexesBucket == nil {
		return nil, 0, database.Error{ErrorCode: database.ErrCorruption, Description: "missing index tips bucket"}
	}
	serialized := indexesBucket.Get(idxKey)
	if len(serialized) != chainhash.HashSize+4 {
		return nil, 0, database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: fmt.Sprintf("invalid index %q tip length %d", idxKey, len(serialized)),
		}
	}

	var hash chainhash.Hash
	copy(hash[:], serialized[:chainhash.HashSize])
	height := int32(byteOrder.Uint32(serialized[chainhash.HashSize:]))
	if height < -1 || (height == -1 && hash != (chainhash.Hash{})) {
		return nil, 0, database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: fmt.Sprintf("invalid tip for index %q at height %d", idxKey, height),
		}
	}
	return &hash, height, nil
}

// An index with its own durable tip can verify that the manager and index
// agree in the same transaction, before interpreting any block data.
type indexTipChecker interface {
	CheckIndexTip(database.Tx, chainhash.Hash, int32) error
}

// Share one decoded block across indexes resuming at the same tip. A
// previously disabled index may still be catching up at another height.
// The cache lives only for the duration of a single read transaction.
type resumeView struct {
	database.Tx
	interrupt <-chan struct{}
	block     *btcutil.Block
	locs      []wire.TxLoc
	spent     []blockchain.SpentTxOut
}

func (v *resumeView) blockAt(hash *chainhash.Hash) (*btcutil.Block, []wire.TxLoc, error) {
	if v.block != nil && *v.block.Hash() == *hash {
		return v.block, v.locs, nil
	}
	raw, err := v.FetchBlock(hash)
	if err != nil {
		return nil, nil, err
	}
	if interruptRequested(v.interrupt) {
		return nil, nil, errInterruptRequested
	}
	var block wire.MsgBlock
	reader := bytes.NewBuffer(raw)
	locs, err := block.DeserializeTxLoc(reader)
	if err != nil || len(locs) == 0 || reader.Len() != 0 || block.BlockHash() != *hash {
		return nil, nil, database.Error{ErrorCode: database.ErrCorruption,
			Description: fmt.Sprintf("invalid index tip block %s", hash), Err: err}
	}
	v.block, v.locs, v.spent = btcutil.NewBlock(&block), locs, nil
	return v.block, locs, nil
}

// Address and filter indexes need the same scripts from the spend
// journal. Only reuse them while the corresponding block is cached.
func (v *resumeView) blockInputs() ([]blockchain.SpentTxOut, error) {
	if v.spent == nil {
		spent, err := blockchain.FetchSpendJournalInTx(v, v.block)
		if err != nil {
			return nil, err
		}
		v.spent = spent
	}
	return v.spent, nil
}

// Indexes without a private tip can still verify the records needed to
// resume at the manager's tip. Do this once after offline rollbacks,
// including when no further blocks need indexing.
type resumePointChecker interface {
	checkResumePoint(*resumeView, *chainhash.Hash) error
}

func dbCheckIndexerTip(tx database.Tx, indexer Indexer, hash *chainhash.Hash, height int32) error {
	if checker, ok := indexer.(indexTipChecker); ok {
		return checker.CheckIndexTip(tx, *hash, height)
	}
	return nil
}

// Check the updated private state before publishing the manager tip. A
// failed read rolls back both the index entries and their progress marker.
func dbCommitIndexerTip(tx database.Tx, indexer Indexer, hash *chainhash.Hash, height int32) error {
	if err := dbCheckIndexerTip(tx, indexer, hash, height); err != nil {
		return err
	}
	return dbPutIndexerTip(tx, indexer.Key(), hash, height)
}

// dbIndexConnectBlock adds all of the index entries associated with the
// given block using the provided indexer and updates the tip of the indexer
// accordingly.  An error will be returned if the current tip for the indexer is
// not the previous block for the passed block.
func dbIndexConnectBlock(dbTx database.Tx, indexer Indexer, block *btcutil.Block,
	stxo []blockchain.SpentTxOut) error {

	// Assert that the block being connected properly connects to the
	// current tip of the index.
	idxKey := indexer.Key()
	curTipHash, height, err := dbFetchIndexerTip(dbTx, idxKey)
	if err != nil {
		return err
	}
	if block.Height() < 0 || block.Height()-1 != height {
		return AssertError(fmt.Sprintf("cannot connect height %d to %s at height %d", block.Height(), indexer.Name(), height))
	}
	if !curTipHash.IsEqual(&block.MsgBlock().Header.PrevBlock) {
		return AssertError(fmt.Sprintf("dbIndexConnectBlock must be "+
			"called with a block that extends the current index "+
			"tip (%s, tip %s, block %s)", indexer.Name(),
			curTipHash, block.Hash()))
	}

	if err := dbCheckIndexerTip(dbTx, indexer, curTipHash, height); err != nil {
		return err
	}

	// Notify the indexer with the connected block so it can index it.
	if err := indexer.ConnectBlock(dbTx, block, stxo); err != nil {
		return err
	}

	// Update the current index tip.
	return dbCommitIndexerTip(dbTx, indexer, block.Hash(), block.Height())
}

// dbIndexDisconnectBlock removes all of the index entries associated with the
// given block using the provided indexer and updates the tip of the indexer
// accordingly.  An error will be returned if the current tip for the indexer is
// not the passed block.
func dbIndexDisconnectBlock(dbTx database.Tx, indexer Indexer, block *btcutil.Block,
	stxo []blockchain.SpentTxOut) error {

	// Assert that the block being disconnected is the current tip of the
	// index.
	idxKey := indexer.Key()
	curTipHash, height, err := dbFetchIndexerTip(dbTx, idxKey)
	if err != nil {
		return err
	}
	if height < 0 || block.Height() != height {
		return AssertError(fmt.Sprintf("cannot disconnect height %d from %s at height %d", block.Height(), indexer.Name(), height))
	}
	if !curTipHash.IsEqual(block.Hash()) {
		return AssertError(fmt.Sprintf("dbIndexDisconnectBlock must "+
			"be called with the block at the current index tip "+
			"(%s, tip %s, block %s)", indexer.Name(),
			curTipHash, block.Hash()))
	}

	if err := dbCheckIndexerTip(dbTx, indexer, curTipHash, height); err != nil {
		return err
	}

	// Notify the indexer with the disconnected block so it can remove all
	// of the appropriate entries.
	if err := indexer.DisconnectBlock(dbTx, block, stxo); err != nil {
		return err
	}

	// Update the current index tip.
	prevHash := &block.MsgBlock().Header.PrevBlock
	return dbCommitIndexerTip(dbTx, indexer, prevHash, block.Height()-1)
}

// Manager defines an index manager that manages multiple optional indexes and
// implements the blockchain.IndexManager interface so it can be seamlessly
// plugged into normal chain processing.
type Manager struct {
	db             database.DB
	enabledIndexes []Indexer
}

// Ensure the Manager type implements the blockchain.IndexManager interface.
var _ blockchain.IndexManager = (*Manager)(nil)

// indexDropKey returns the key for an index which indicates it is in the
// process of being dropped.
func indexDropKey(idxKey []byte) []byte {
	dropKey := make([]byte, len(idxKey)+1)
	dropKey[0] = 'd'
	copy(dropKey[1:], idxKey)
	return dropKey
}

// maybeFinishDrops validates all enabled drop markers in one snapshot
// before resuming the first batch of any interrupted drop.
func (m *Manager) maybeFinishDrops(interrupt <-chan struct{}) error {
	indexNeedsDrop := make([]bool, len(m.enabledIndexes))
	err := m.db.View(func(dbTx database.Tx) error {
		// None of the indexes needs to be dropped if the index tips
		// bucket hasn't been created yet.
		indexesBucket := dbTx.Metadata().Bucket(indexTipsBucketName)
		if indexesBucket == nil {
			return nil
		}

		// Mark the indexer as requiring a drop if one is already in
		// progress.
		for i, indexer := range m.enabledIndexes {
			pending, err := pendingDrop(indexesBucket, indexer.Key(), indexer.Name())
			if err != nil {
				return err
			}
			indexNeedsDrop[i] = pending
		}

		return nil
	})
	if err != nil {
		return err
	}

	if interruptRequested(interrupt) {
		return errInterruptRequested
	}

	// Finish dropping any of the enabled indexes that are already in the
	// middle of being dropped.
	for i, indexer := range m.enabledIndexes {
		if !indexNeedsDrop[i] {
			continue
		}

		log.Infof("Resuming %s drop", indexer.Name())
		err := dropIndex(m.db, indexer.Key(), indexer.Name(), interrupt)
		if err != nil {
			return err
		}
	}

	return nil
}

// maybeCreateIndexes determines if each of the enabled indexes have already
// been created and creates them if not.
func (m *Manager) maybeCreateIndexes(dbTx database.Tx, interrupt <-chan struct{}) error {
	indexesBucket := dbTx.Metadata().Bucket(indexTipsBucketName)
	for _, indexer := range m.enabledIndexes {
		// Nothing to do if the index tip already exists.
		idxKey := indexer.Key()
		if indexesBucket.Get(idxKey) != nil {
			continue
		}

		// The tip for the index does not exist, so create it and
		// invoke the create callback for the index so it can perform
		// any one-time initialization it requires.
		if interruptRequested(interrupt) {
			return errInterruptRequested
		}
		if err := indexer.Create(dbTx); err != nil {
			return err
		}
		// Creation of all enabled indexes is a single transaction.
		// Abort it before publishing an incomplete set of tips.
		if interruptRequested(interrupt) {
			return errInterruptRequested
		}

		// Set the tip for the index to values which represent an
		// uninitialized index.
		err := dbPutIndexerTip(dbTx, idxKey, &chainhash.Hash{}, -1)
		if err != nil {
			return err
		}
		// Treat tip creation and the index rows as one startup batch.
		if interruptRequested(interrupt) {
			return errInterruptRequested
		}
	}

	return nil
}

// checkTipHeight compares known blocks on either branch before changing
// manager state. Older offline blocks without an index node still use
// the stored block and the active ancestor check during rollback.
func checkTipHeight(chain *blockchain.BlockChain, indexer Indexer, hash *chainhash.Hash, height int32) error {
	info, err := chain.BlockInfoByHash(hash)
	if err != nil || info.Height == height {
		return nil
	}
	return database.Error{
		ErrorCode: database.ErrCorruption,
		Description: fmt.Sprintf("%s tip %v at height %d belongs to branch height %d",
			indexer.Name(), hash, height, info.Height),
	}
}

// initUpdate honors shutdown both before waiting for a write transaction
// and after acquiring it. Once a block update starts, allow it to finish so
// the next startup can resume from that block.
func (m *Manager) initUpdate(interrupt <-chan struct{}, update func(database.Tx) error) error {
	if interruptRequested(interrupt) {
		return errInterruptRequested
	}
	return m.db.Update(func(tx database.Tx) error {
		if interruptRequested(interrupt) {
			return errInterruptRequested
		}
		return update(tx)
	})
}

// syncIndexerTip updates the manager bookkeeping for an index that reports an
// authoritative tip after performing its own initialization.
func (m *Manager) syncIndexerTip(chain *blockchain.BlockChain, indexer Indexer,
	interrupt <-chan struct{}) error {

	tipSource, ok := indexer.(TipSource)
	if !ok {
		return nil
	}

	hash, height, err := tipSource.IndexTip()
	if err != nil {
		return fmt.Errorf("failed to fetch %s tip: %w", indexer.Name(), err)
	}
	if hash == nil {
		return fmt.Errorf("failed to fetch %s tip: nil hash", indexer.Name())
	}

	if err := checkTipHeight(chain, indexer, hash, height); err != nil {
		return err
	}

	err = m.initUpdate(interrupt, func(dbTx database.Tx) error {
		return dbCommitIndexerTip(dbTx, indexer, hash, height)
	})
	if err != nil {
		return fmt.Errorf("failed to synchronize %s tip: %w",
			indexer.Name(), err)
	}
	return nil
}

// Init initializes the enabled indexes.  This is called during chain
// initialization and primarily consists of catching up all indexes to the
// current best chain tip.  This is necessary since each index can be disabled
// and re-enabled at any time and attempting to catch-up indexes at the same
// time new blocks are being downloaded would lead to an overall longer time to
// catch up due to the I/O contention.
//
// This is part of the blockchain.IndexManager interface.
func (m *Manager) Init(chain *blockchain.BlockChain, interrupt <-chan struct{}) error {
	// Nothing to do when no indexes are enabled.
	if len(m.enabledIndexes) == 0 {
		return nil
	}

	if interruptRequested(interrupt) {
		return errInterruptRequested
	}

	// Finish any drops that were previously interrupted.
	if err := m.maybeFinishDrops(interrupt); err != nil {
		return err
	}

	// Create can also migrate an existing index whose manager tip is
	// missing. Give it the current shutdown signal before starting work,
	// including on a retry after an interrupted initialization.
	for _, indexer := range m.enabledIndexes {
		if interruptible, ok := indexer.(InterruptibleIndexer); ok {
			interruptible.SetInterrupt(interrupt)
		}
	}

	// Create the initial state for the indexes as needed.
	err := m.initUpdate(interrupt, func(dbTx database.Tx) error {
		// Create the bucket for the current tips as needed.
		meta := dbTx.Metadata()
		_, err := meta.CreateBucketIfNotExists(indexTipsBucketName)
		if err != nil {
			return err
		}

		return m.maybeCreateIndexes(dbTx, interrupt)
	})
	if err != nil {
		return err
	}

	// Initialize each of the enabled indexes.
	for _, indexer := range m.enabledIndexes {
		if interruptRequested(interrupt) {
			return errInterruptRequested
		}
		if err := indexer.Init(); err != nil {
			return err
		}
		if interruptRequested(interrupt) {
			return errInterruptRequested
		}

		// Some indexes can initialize from a current-state snapshot instead
		// of replaying every historical block.  Keep the manager's tip in
		// sync with the authoritative tip produced by that initialization.
		if err := m.syncIndexerTip(chain, indexer, interrupt); err != nil {
			return err
		}
	}

	// Rollback indexes to the main chain if their tip is an orphaned fork.
	// This is fairly unlikely, but it can happen if the chain is
	// reorganized while the index is disabled.  This has to be done in
	// reverse order because later indexes can depend on earlier ones.
	for i := len(m.enabledIndexes); i > 0; i-- {
		if interruptRequested(interrupt) {
			return errInterruptRequested
		}
		indexer := m.enabledIndexes[i-1]

		// Fetch the current tip for the index.
		var height int32
		var hash *chainhash.Hash
		err := m.db.View(func(dbTx database.Tx) error {
			idxKey := indexer.Key()
			hash, height, err = dbFetchIndexerTip(dbTx, idxKey)
			return err
		})
		if err != nil {
			return err
		}

		// Nothing to do if the index does not have any entries yet.
		if height == -1 {
			continue
		}

		// Loop until the tip is a block that exists in the main chain.
		initialHeight := height
		for !chain.MainChainHasBlock(hash) {
			if interruptRequested(interrupt) {
				return errInterruptRequested
			}
			if err := checkTipHeight(chain, indexer, hash, height); err != nil {
				return err
			}
			block, err := m.offlineBlock(hash, height)
			if err != nil {
				return err
			}

			spentTxos, err := m.offlineInputs(chain, indexer, block, interrupt)
			if err != nil {
				return err
			}

			// With the block and stxo set for that block retrieved,
			// we can now update the index itself.
			err = m.initUpdate(interrupt, func(dbTx database.Tx) error {
				// Remove all of the index entries associated
				// with the block and update the indexer tip.
				err = dbIndexDisconnectBlock(
					dbTx, indexer, block, spentTxos,
				)
				if err != nil {
					return err
				}

				// Update the tip to the previous block.
				hash = &block.MsgBlock().Header.PrevBlock
				height--

				return nil
			})
			if err != nil {
				return err
			}

			if interruptRequested(interrupt) {
				return errInterruptRequested
			}
		}

		activeHeight, err := chain.BlockHeightByHash(hash)
		if err != nil {
			return err
		}
		if activeHeight != height {
			return database.Error{
				ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("%s tip %v at height %d belongs to active height %d",
					indexer.Name(), hash, height, activeHeight),
			}
		}
		if initialHeight != height {
			log.Infof("Removed %d orphaned blocks from %s "+
				"(heights %d to %d)", initialHeight-height,
				indexer.Name(), height+1, initialHeight)
		}
	}

	// Fetch the current tip heights for each index along with tracking the
	// lowest one so the catchup code only needs to start at the earliest
	// block and is able to skip connecting the block for the indexes that
	// don't need it.
	bestHeight := chain.BestSnapshot().Height
	lowestHeight := bestHeight
	indexerHeights := make([]int32, len(m.enabledIndexes))
	err = m.db.View(func(dbTx database.Tx) error {
		view := &resumeView{Tx: dbTx, interrupt: interrupt}
		for i, indexer := range m.enabledIndexes {
			if interruptRequested(interrupt) {
				return errInterruptRequested
			}
			idxKey := indexer.Key()
			hash, height, err := dbFetchIndexerTip(dbTx, idxKey)
			if err != nil {
				return err
			}
			if checker, ok := indexer.(resumePointChecker); ok && height >= 0 {
				if err := checker.checkResumePoint(view, hash); err != nil {
					return err
				}
			}

			log.Debugf("Current %s tip (height %d, hash %v)",
				indexer.Name(), height, hash)
			indexerHeights[i] = height
			if height < lowestHeight {
				lowestHeight = height
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	if interruptRequested(interrupt) {
		return errInterruptRequested
	}

	// Nothing to index if all of the indexes are caught up.
	if lowestHeight == bestHeight {
		return nil
	}

	// Create a progress logger for the indexing process below.
	progressLogger := newBlockProgressLogger("Indexed", log)

	// At this point, one or more indexes are behind the current best chain
	// tip and need to be caught up, so log the details and loop through
	// each block that needs to be indexed.
	log.Infof("Catching up indexes from height %d to %d", lowestHeight,
		bestHeight)
	for height := lowestHeight; height < bestHeight; {
		height++
		// Load the block for the height since it is required to index
		// it.
		block, err := chain.BlockByHeight(height)
		if err != nil {
			return err
		}

		// Connect the block for all indexes that need it.
		var spentTxos []blockchain.SpentTxOut
		for i, indexer := range m.enabledIndexes {
			// Each successful transaction has its own durable tip, so
			// a restart can resume between indexes at the same height.
			if interruptRequested(interrupt) {
				return errInterruptRequested
			}
			// Skip indexes that don't need to be updated with this
			// block.
			if indexerHeights[i] >= height {
				continue
			}

			// When the index requires all of the referenced txouts
			// and they haven't been loaded yet, they need to be
			// retrieved from the spend journal.
			if spentTxos == nil && indexNeedsInputs(indexer) {
				spentTxos, err = chain.FetchSpendJournal(block)
				if err != nil {
					return err
				}
			}

			err := m.initUpdate(interrupt, func(dbTx database.Tx) error {
				return dbIndexConnectBlock(
					dbTx, indexer, block, spentTxos,
				)
			})
			if err != nil {
				return err
			}
			indexerHeights[i] = height
		}

		// Log indexing progress.
		progressLogger.LogBlockHeight(block)

		if interruptRequested(interrupt) {
			return errInterruptRequested
		}
	}

	log.Infof("Indexes caught up to height %d", bestHeight)
	return nil
}

// indexNeedsInputs returns whether or not the index needs access to the txouts
// referenced by the transaction inputs being indexed.
func indexNeedsInputs(index Indexer) bool {
	if idx, ok := index.(NeedsInputser); ok {
		return idx.NeedsInputs()
	}

	return false
}

// ConnectBlock must be invoked when a block is extending the main chain.  It
// keeps track of the state of each index it is managing, performs some sanity
// checks, and invokes each indexer.
//
// This is part of the blockchain.IndexManager interface.
func (m *Manager) ConnectBlock(dbTx database.Tx, block *btcutil.Block,
	stxos []blockchain.SpentTxOut) error {

	// Call each of the currently active optional indexes with the block
	// being connected so they can update accordingly.
	for _, index := range m.enabledIndexes {
		err := dbIndexConnectBlock(dbTx, index, block, stxos)
		if err != nil {
			return err
		}
	}
	return nil
}

// DisconnectBlock must be invoked when a block is being disconnected from the
// end of the main chain.  It keeps track of the state of each index it is
// managing, performs some sanity checks, and invokes each indexer to remove
// the index entries associated with the block.
//
// This is part of the blockchain.IndexManager interface.
func (m *Manager) DisconnectBlock(dbTx database.Tx, block *btcutil.Block,
	stxo []blockchain.SpentTxOut) error {

	// Undo in reverse dependency order as in offline recovery. The
	// address index must see the transaction index's block ID until
	// the address rows have been checked and removed.
	for _, index := range slices.Backward(m.enabledIndexes) {
		err := dbIndexDisconnectBlock(dbTx, index, block, stxo)
		if err != nil {
			return err
		}
	}
	return nil
}

// NewManager snapshots the list of enabled indexes in dependency order.
//
// The manager returned satisfies the blockchain.IndexManager interface and thus
// cleanly plugs into the normal blockchain processing path.
func NewManager(db database.DB, enabledIndexes []Indexer) *Manager {
	return &Manager{
		db:             db,
		enabledIndexes: slices.Clone(enabledIndexes),
	}
}
