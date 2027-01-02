// Copyright (c) 2025-2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/errutil"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

const (
	// indexName is the human-readable name for the index.
	indexName = "expiry index"
)

// ErrRebuildInterrupted indicates that shutdown interrupted an expiry
// index maintenance operation.
var ErrRebuildInterrupted = errors.New("expiry index rebuild interrupted")
var errRebuildReset = errors.New("failed to clear expiry index for rebuild")
var errRebuildSnapshot = errors.New("inconsistent expiry rebuild snapshot")
var errIndexClearing = errors.New("expiry index stats unavailable during batched clear")

// ChainAccessor provides read-only access to blockchain state needed by the
// expiry index for rebuild and catch-up operations. This interface decouples
// the index from the concrete blockchain.BlockChain type, allowing the chain
// instance to be injected after construction (since indexers are created
// before the blockchain in btcd's initialization sequence).
type ChainAccessor interface {
	// BestHeight returns the current best chain tip height.
	BestHeight() int32

	// BlockByHeight returns the block at the given height on the main chain.
	BlockByHeight(height int32) (*btcutil.Block, error)

	// FetchSpendJournal returns the spent transaction outputs for the
	// given block. The returned slice is a flat list ordered by
	// transaction order (excluding coinbase) then input order.
	FetchSpendJournal(block *btcutil.Block) ([]blockchain.SpentTxOut, error)

	// ForEachUTXO iterates over all unspent outputs and calls fn for each.
	// If fn returns a non-nil error, iteration stops and that error is
	// returned. Height-only accessors use block replay for rebuilds.
	ForEachUTXO(fn func(outpoint wire.OutPoint, height int32) error) error
}

type amountAwareChainAccessor interface {
	ForEachUTXOWithAmount(fn func(outpoint wire.OutPoint, height int32, amount int64) error) error
}

type snapshotChainAccessor interface {
	ForEachUTXOAtTip(int32, func(wire.OutPoint, int32, int64) error) (chainhash.Hash, error)
}

// A UTXO snapshot must describe outputs that could exist at the supplied
// height. Invalid source rows must never trigger a silent replay fallback.
func checkSnapshotUTXO(height, tip int32, amount int64) error {
	if height < 0 || height > tip || amount < 0 || amount > btcutil.MaxSatoshi {
		return database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: fmt.Sprintf("invalid snapshot UTXO at height %d with amount %d for tip %d", height, amount, tip),
		}
	}
	return nil
}

// Ensure the ExpiryIndex type implements the indexers.Indexer interface.
var _ indexers.Indexer = (*ExpiryIndex)(nil)
var _ indexers.TipSource = (*ExpiryIndex)(nil)
var _ indexers.InterruptibleIndexer = (*ExpiryIndex)(nil)

// ExpiryIndex tracks UTXOs by expiry height.
type ExpiryIndex struct {
	// db is the database instance for the index
	db database.DB

	// params contains the chain parameters
	params *chaincfg.Params

	// expiryParams contains the expiry-specific parameters
	expiryParams *ExpiryParams

	// curTipHeight tracks the current tip height that has been indexed
	curTipHeight int32

	// disabled indicates whether the index is disabled
	disabled bool

	// chain provides access to blockchain state for rebuild operations.
	// May be nil until SetChainAccessor is called.
	chain ChainAccessor

	// initialized prevents an accessor injected during blockchain startup
	// from rebuilding before Init has loaded the persisted index state.
	initialized bool

	// A requested reset must wait until the preceding optional indexes
	// have initialized and the node's source snapshot is available.
	reindexOnInit bool

	// interrupt is closed when node shutdown is requested.
	interrupt <-chan struct{}

	// Only the opt-in shared store memoizes miner and RPC requests.
	// Reorg views and independent block validation bypass this cache.
	sharedQueries *sharedQueryCache
}

// RequestReindex schedules one explicit reset during node initialization.
// Call before Init with the recovered chain accessor configured.
func (idx *ExpiryIndex) RequestReindex() {
	idx.reindexOnInit = true
}

// SetInterrupt provides the node shutdown signal used by long-running rebuild
// and catch-up operations.
func (idx *ExpiryIndex) SetInterrupt(interrupt <-chan struct{}) {
	idx.interrupt = interrupt
}

func (idx *ExpiryIndex) interruptRequested() bool {
	if idx.interrupt == nil {
		return false
	}
	select {
	case <-idx.interrupt:
		return true
	default:
		return false
	}
}

// SetChainAccessor injects the blockchain accessor. When called before Init,
// Init performs the rebuild and propagates failures through node startup. When
// called after Init, this method picks up the deferred rebuild and logs errors
// for compatibility with callers that inject the accessor later.
func (idx *ExpiryIndex) SetChainAccessor(chain ChainAccessor) {
	idx.chain = chain

	// When injected before Init, Init itself performs the rebuild and returns
	// any error through the normal blockchain startup path.
	if idx.disabled || !idx.initialized {
		return
	}
	// Block callbacks may have returned before a surrounding transaction
	// was aborted. Always resume from the durable tip.
	_, height, err := idx.IndexTip()
	if err != nil {
		log.Errorf("ExpiryIndex: cannot read deferred rebuild tip: %v", err)
		return
	}
	if err := idx.smartRebuild(height); err != nil {
		log.Errorf("ExpiryIndex: deferred smartRebuild failed: %v", err)
	}
}

// NewExpiryIndex returns a new expiry index instance.
func NewExpiryIndex(db database.DB, params *chaincfg.Params) (*ExpiryIndex, error) {
	if params == nil {
		return nil, fmt.Errorf("chain params is nil")
	}

	expiryParams := GetExpiryParams(params)

	if expiryParams == nil {
		return nil, fmt.Errorf("expiry index not supported for network %s", params.Name)
	}

	disabled := false

	index := &ExpiryIndex{
		db:           db,
		params:       params,
		expiryParams: expiryParams,
		curTipHeight: -1, // Will be set during Init()
		disabled:     disabled,
	}
	if sharedutxo.Managed(db) {
		index.sharedQueries = new(sharedQueryCache)
	}

	return index, nil
}

// Key returns the database key to use for the index as a byte slice.
func (idx *ExpiryIndex) Key() []byte {
	return []byte("expiryindex")
}

// Name returns the human-readable name of the index.
func (idx *ExpiryIndex) Name() string {
	return indexName
}

// IndexTip returns the authoritative tip represented by the expiry index.
// It allows the generic index manager to synchronize its own tip after a fast
// UTXO-set rebuild.
func (idx *ExpiryIndex) IndexTip() (*chainhash.Hash, int32, error) {
	var tipHash chainhash.Hash
	var tipHeight int32
	err := idx.db.View(func(dbTx database.Tx) error {
		var err error
		tipHeight, err = checkedTipHeight(dbTx)
		if err != nil {
			return err
		}
		tipHash, err = checkedTipHash(dbTx, tipHeight)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	return &tipHash, tipHeight, nil
}

// Create is invoked when the indexer manager determines the index needs
// to be created for the first time.
func (idx *ExpiryIndex) Create(dbTx database.Tx) error {
	if sharedutxo.Active(dbTx) {
		return fmt.Errorf("shared expiry requires its own manager")
	}
	// Do nothing if the index is disabled
	if idx.disabled {
		return nil
	}

	// Create the buckets for the expiry index
	if err := createExpiryIndexBuckets(dbTx); err != nil {
		return fmt.Errorf("failed to create expiry index buckets: %w", err)
	}

	// The manager's tip can be absent while the expiry database already
	// exists. Preserve its schema version for Init to inspect before reset.
	version, err := checkedIndexVersion(dbTx)
	if err != nil {
		return fmt.Errorf("failed to read index version: %w", err)
	}
	if version == 0 {
		// Only a genuinely new index can acquire a version here. The
		// manager may have lost its tip while the index still has rows.
		if dbTx.Metadata().Bucket(bktExpiryMeta).Cursor().First() ||
			checkEmptyMappings(dbTx) != nil {
			if idx.reindexOnInit {
				// Defer to Init so it can verify the source before reset.
				return nil
			}
			return errMissingIndexVersion
		}
		if err := dbPutIndexVersion(dbTx, CurrentIndexVersion); err != nil {
			return fmt.Errorf("failed to store index version: %w", err)
		}
	} else if version != CurrentIndexVersion || idx.reindexOnInit {
		return nil
	}
	_, statsInitialized, err := dbGetIndexStats(dbTx)
	if errors.Is(err, errIndexClearing) {
		// Init will finish clearing before attempting a legacy migration.
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to inspect index stats: %w", err)
	}
	if !statsInitialized {
		if err := migrateIndexStats(dbTx, idx.interrupt); err != nil {
			return fmt.Errorf("failed to initialize index stats: %w", err)
		}
	}

	return nil
}

// Init initializes the expiry index. This is part of the blockchain.Indexer
// interface.
func (idx *ExpiryIndex) Init() error {
	if sharedutxo.Managed(idx.db) {
		return fmt.Errorf("shared expiry requires its own manager")
	}
	idx.initialized = false
	// Do nothing if the index is disabled
	if idx.disabled {
		return nil
	}

	// Validate that we have expiry parameters
	if idx.expiryParams == nil {
		return fmt.Errorf("expiry parameters not available for network")
	}

	// Validate the source before an explicit reset or a schema upgrade
	// can invalidate a previously published index.
	if idx.chain != nil {
		if err := checkRebuildHeight(idx.chain.BestHeight()); err != nil {
			return err
		}
	}

	if idx.reindexOnInit {
		if err := idx.requireChain(); err != nil {
			return err
		}
		log.Warnf("ExpiryIndex: explicit reindex requested")
		if err := idx.resetFromChain(); err != nil {
			return err
		}
		idx.reindexOnInit = false
	}

	// Open a read transaction to get the current tip height
	var indexTipHeight int32 = -1
	var storedVersion uint16
	err := idx.db.View(func(dbTx database.Tx) error {
		// Check index version compatibility
		version, err := checkedIndexVersion(dbTx)
		if err != nil {
			return fmt.Errorf("failed to get index version: %w", err)
		}
		if version == 0 {
			return errMissingIndexVersion
		}
		storedVersion = version

		// Get the current tip height
		indexTipHeight, err = checkedTipHeight(dbTx)
		if err != nil {
			return fmt.Errorf("failed to get tip height: %w", err)
		}
		if storedVersion != CurrentIndexVersion {
			return nil
		}
		if _, err := checkedTipHash(dbTx, indexTipHeight); err != nil {
			return err
		}
		if indexTipHeight >= 0 {
			return checkPublishedState(dbTx)
		}
		return nil
	})

	if err != nil {
		return err
	}

	if storedVersion != CurrentIndexVersion {
		// An incompatible schema cannot be audited safely. Do not discard
		// a potentially committed root without an operator decision.
		if idx.params.Net == wire.ObtcMainNet && indexTipHeight >= 0 &&
			idx.commitmentsStarted(indexTipHeight) {
			return fmt.Errorf("cannot reset expiry index version %d after activation, preserve the database and verify the committed history", storedVersion)
		}
		log.Infof("ExpiryIndex: resetting index for version upgrade %d -> %d",
			storedVersion, CurrentIndexVersion)
		err = idx.resetFromChain()
		if err != nil {
			return fmt.Errorf("failed to reset index for version upgrade: %w", err)
		}
		indexTipHeight = -1
	}

	if err := idx.ensurePersistedStats(); err != nil {
		return fmt.Errorf("failed to initialize persisted index stats: %w", err)
	}

	if err := idx.checkBIP30State(indexTipHeight); err != nil {
		return err
	}

	// Set the current tip height
	idx.curTipHeight = indexTipHeight
	// A failed rebuild must not enable an implicit retry in a later
	// SetChainAccessor call which cannot return the error to the caller.
	if idx.chain != nil {
		if err := idx.smartRebuild(indexTipHeight); err != nil {
			return err
		}
	} else {
		log.Infof("ExpiryIndex: Init complete (tip=%d), rebuild deferred until chain accessor is set", indexTipHeight)
	}
	idx.initialized = true
	return nil
}

// ConnectBlock is invoked by the index manager when a new block has been
// connected to the main chain. This indexer adds entries for all the new
// UTXOs created by the block and maintains the MuHash accumulator.
//
// If the expiry commitment is active at this height, the pre-state root
// (i.e. Root_{n-1}) is validated against the coinbase commitment before
// processing any transactions.
func (idx *ExpiryIndex) ConnectBlock(dbTx database.Tx, block *btcutil.Block,
	stxos []blockchain.SpentTxOut) error {
	if sharedutxo.Active(dbTx) {
		return idx.applyShared(dbTx, block, stxos, false, false)
	}

	// Do nothing if the index is disabled
	if idx.disabled {
		return nil
	}

	// Check if indexing is enabled at this height
	blockHeight := block.Height()
	if !idx.expiryParams.IsIndexingEnabled(blockHeight) {
		// Update tip height but don't process the block
		if err := dbPutTipHeightIndexed(dbTx, blockHeight); err != nil {
			return err
		}
		return dbPutAccumulatorTipHash(dbTx, block.Hash())
	}
	idx.devLogf("ExpiryIndex ConnectBlock start height=%d txs=%d stxos=%d",
		blockHeight, len(block.Transactions()), len(stxos))

	// Load current accumulator state (represents Root_{n-1}).
	mh, err := dbGetAccumulatorState(dbTx)
	if err != nil {
		return fmt.Errorf("failed to load accumulator: %w", err)
	}

	// Validate the expiry commitment before processing (pre-state commitment).
	// Avoid an expensive modular inverse when no commitment is required.
	if idx.isCommitmentActive(blockHeight) {
		if err := idx.validateExpiryCommitment(block, mh.Digest()); err != nil {
			return err
		}
	}

	if err := idx.removeBIP30Contribution(dbTx, block, mh); err != nil {
		return err
	}

	// Process all transactions in the block.
	blockHash := block.Hash()
	spentCount := 0
	addedCount := 0
	genesisCreatedCount := 0
	unspendableCount := 0
	for txIdx, tx := range block.Transactions() {
		msgTx := tx.MsgTx()

		// Skip the coinbase transaction inputs (they don't spend existing UTXOs)
		if !blockchain.IsCoinBaseTx(msgTx) {
			// Process spent UTXOs (remove from index)
			for _, txIn := range msgTx.TxIn {
				op := &txIn.PreviousOutPoint

				if err := idx.removeIndexedOutput(dbTx, op, mh, nil, nil); err != nil {
					return fmt.Errorf("failed to disconnect txout %v: %w",
						txIn.PreviousOutPoint, err)
				}
				spentCount++
			}
		}

		// Process new UTXOs (add to index), skip outputs that are never part of
		// the spendable UTXO set represented by validation.
		for voutIdx, txOut := range msgTx.TxOut {
			if !idx.shouldIndexCreateHeight(blockHeight) {
				genesisCreatedCount++
				continue
			}
			if txscript.IsUnspendable(txOut.PkScript) {
				unspendableCount++
				continue
			}

			outpoint := &wire.OutPoint{
				Hash:  *tx.Hash(),
				Index: uint32(voutIdx),
			}

			expiryKey := idx.expiryParams.CalculateExpiryKey(blockHeight)
			mh.Add(computeEntryData(outpoint, expiryKey))

			if err := idx.connectTxOut(dbTx, outpoint, blockHeight, txOut.Value); err != nil {
				return fmt.Errorf("failed to connect txout %v: %w", outpoint, err)
			}
			addedCount++
		}

		// Log progress for large blocks
		if txIdx > 0 && txIdx%1000 == 0 {
			log.Debugf("Processed %d/%d transactions in block %v",
				txIdx, len(block.Transactions()), blockHash)
		}
	}

	// Store updated accumulator (now represents Root_n).
	if err := dbPutAccumulatorState(dbTx, mh); err != nil {
		return fmt.Errorf("failed to store accumulator: %w", err)
	}
	if err := dbPutAccumulatorTipHash(dbTx, block.Hash()); err != nil {
		return fmt.Errorf("failed to store accumulator tip hash: %w", err)
	}

	// Update the tip height
	if err := dbPutTipHeightIndexed(dbTx, blockHeight); err != nil {
		return fmt.Errorf("failed to update tip height: %w", err)
	}

	// Update our internal state
	idx.curTipHeight = blockHeight
	if idx.devLogEnabled() {
		idx.devLogf("ExpiryIndex ConnectBlock done height=%d spent=%d added=%d skippedGenesisCreated=%d skippedUnspendable=%d root=%x",
			blockHeight, spentCount, addedCount, genesisCreatedCount, unspendableCount, mh.Digest())
	}

	return nil
}

// DisconnectBlock is invoked by the index manager when a block has been
// disconnected from the main chain. This indexer removes entries for all
// the UTXOs created by the block and rolls back the MuHash accumulator.
func (idx *ExpiryIndex) DisconnectBlock(dbTx database.Tx, block *btcutil.Block,
	stxos []blockchain.SpentTxOut) error {
	if sharedutxo.Active(dbTx) {
		return idx.applyShared(dbTx, block, stxos, true, false)
	}

	// Do nothing if the index is disabled
	if idx.disabled {
		return nil
	}

	blockHeight := block.Height()

	// Check if indexing was enabled at this height
	if !idx.expiryParams.IsIndexingEnabled(blockHeight) {
		// Update tip height but don't process the block
		if err := dbPutTipHeightIndexed(dbTx, blockHeight-1); err != nil {
			return err
		}
		prevHash := &block.MsgBlock().Header.PrevBlock
		return dbPutAccumulatorTipHash(dbTx, prevHash)
	}

	// Load current accumulator state.
	mh, err := dbGetAccumulatorState(dbTx)
	if err != nil {
		return fmt.Errorf("failed to load accumulator: %w", err)
	}

	if idx.params.Net == wire.ObtcMainNet {
		if _, _, ok := blockchain.BIP30Overwrite(block); ok {
			if err := dbPutBIP30Stage(dbTx, blockHeight-1); err != nil {
				return err
			}
		}
	}

	// The journal is in forward transaction and input order. Check its
	// size before undo, then walk transaction boundaries backwards without
	// allocating a per-transaction offset table.
	transactions := block.Transactions()
	offset := 0
	for i, tx := range transactions {
		if i != 0 {
			offset += len(tx.MsgTx().TxIn)
		}
	}
	if len(stxos) < offset {
		return fmt.Errorf("stxo index %d out of range (expected %d inputs)", len(stxos), offset)
	}
	if len(stxos) > offset {
		return fmt.Errorf("unexpected spent journal length: got %d, want %d", len(stxos), offset)
	}

	for txIdx := len(transactions) - 1; txIdx >= 0; txIdx-- {
		tx := transactions[txIdx]
		msgTx := tx.MsgTx()

		// Remove new UTXOs that were created by this block (reverse of Add).
		for voutIdx := len(msgTx.TxOut) - 1; voutIdx >= 0; voutIdx-- {
			if !idx.shouldIndexCreateHeight(blockHeight) {
				continue
			}
			if txscript.IsUnspendable(msgTx.TxOut[voutIdx].PkScript) {
				continue
			}

			outpoint := &wire.OutPoint{
				Hash:  *tx.Hash(),
				Index: uint32(voutIdx),
			}

			if err := idx.removeIndexedOutput(dbTx, outpoint, mh, block, msgTx.TxOut[voutIdx]); err != nil {
				return fmt.Errorf("failed to disconnect txout %v: %w", outpoint, err)
			}
		}

		// Restore spent UTXOs (re-add to index, reverse of Remove).
		// Skip coinbase (txIdx 0) as it doesn't spend existing UTXOs.
		if txIdx != 0 {
			offset -= len(msgTx.TxIn)
			for vinIdx, txIn := range msgTx.TxIn {
				stxo := stxos[offset+vinIdx]
				// Genesis replay may use the uninitialized height (-1).
				if stxo.Height > blockHeight || (stxo.Height < 0 && blockHeight > 0) {
					return fmt.Errorf("invalid spent output height %d at block %d", stxo.Height, blockHeight)
				}
				if !idx.shouldIndexCreateHeight(stxo.Height) {
					continue
				}

				// Re-add to accumulator (reverse of the Remove done in ConnectBlock).
				op := &txIn.PreviousOutPoint
				expiryKey := idx.expiryParams.CalculateExpiryKey(stxo.Height)
				mh.Add(computeEntryData(op, expiryKey))

				if err := idx.connectTxOut(dbTx, op, stxo.Height, stxo.Amount); err != nil {
					return fmt.Errorf("failed to reconnect txout %v: %w",
						txIn.PreviousOutPoint, err)
				}
			}
		}
	}

	// Store rolled-back accumulator (now represents Root_{n-1}).
	if err := dbPutAccumulatorState(dbTx, mh); err != nil {
		return fmt.Errorf("failed to store accumulator: %w", err)
	}
	prevHash := &block.MsgBlock().Header.PrevBlock
	if err := dbPutAccumulatorTipHash(dbTx, prevHash); err != nil {
		return fmt.Errorf("failed to store accumulator tip hash: %w", err)
	}

	// Update the tip height
	if err := dbPutTipHeightIndexed(dbTx, blockHeight-1); err != nil {
		return fmt.Errorf("failed to update tip height: %w", err)
	}

	// Update our internal state
	idx.curTipHeight = blockHeight - 1

	return nil
}

func putTxOutMapping(dbTx database.Tx, outpoint *wire.OutPoint, expiryKey uint64,
	amounts ...int64) error {
	return putTxOutMappingInternal(dbTx, outpoint, expiryKey, true, amounts...)
}

// putTxOutMappingWithoutStats is used only by bulk rebuilds, which calculate
// counters in memory and persist them with each committed batch.
func putTxOutMappingWithoutStats(dbTx database.Tx, outpoint *wire.OutPoint,
	expiryKey uint64, amounts ...int64) error {

	return putTxOutMappingInternal(dbTx, outpoint, expiryKey, false, amounts...)
}

func putTxOutMappingInternal(dbTx database.Tx, outpoint *wire.OutPoint,
	expiryKey uint64, updateStats bool, amounts ...int64) error {

	amount := int64(0)
	if len(amounts) > 0 {
		amount = amounts[0]
	}

	outpointBucket := dbTx.Metadata().Bucket(bktOutpoint2Expiry)
	if outpointBucket == nil {
		return fmt.Errorf("outpoint-to-expiry bucket does not exist")
	}

	expiryBucket := dbTx.Metadata().Bucket(bktExpiry2Outpoints)
	if expiryBucket == nil {
		return fmt.Errorf("expiry-to-outpoints bucket does not exist")
	}

	reapBucket := dbTx.Metadata().Bucket(bktReapStrictCandidates)
	if reapBucket == nil {
		return fmt.Errorf("REAP strict candidate bucket does not exist")
	}

	reapOutpointBucket := dbTx.Metadata().Bucket(bktOutpoint2ReapStrict)
	if reapOutpointBucket == nil {
		return fmt.Errorf("outpoint-to-REAP-strict bucket does not exist")
	}
	encodedOutpoint := encodeOutPoint(outpoint)
	encodedExpiryKey := encodeExpiryKey(expiryKey)
	compositeKey := encodeExpiryOutpointCompositeKey(expiryKey, outpoint)
	reapKey, err := encodeReapStrictCompositeKey(expiryKey, amount, outpoint)
	if err != nil {
		return err
	}
	var stats persistedIndexStats
	if updateStats {
		stats, err = statsForUpdate(dbTx)
		if err != nil {
			return err
		}
	}
	if existing := outpointBucket.Get(encodedOutpoint); existing != nil {
		if !updateStats {
			return database.Error{ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("inconsistent rebuild source: outpoint %s is duplicated", outpoint)}
		}
		oldExpiryKey, err := decodeExpiryKey(existing)
		if err != nil {
			return fmt.Errorf("inconsistent index: invalid expiry mapping for outpoint %s: %w",
				outpoint, err)
		}
		oldCompositeKey := encodeExpiryOutpointCompositeKey(oldExpiryKey, outpoint)
		if expiryBucket.Get(oldCompositeKey) == nil {
			return fmt.Errorf("inconsistent index: expiry mapping for outpoint %s is missing", outpoint)
		}
		existingReapKey := reapOutpointBucket.Get(encodedOutpoint)
		if existingReapKey == nil || reapBucket.Get(existingReapKey) == nil {
			return fmt.Errorf("inconsistent index: REAP mapping for outpoint %s is missing", outpoint)
		}
		if _, err := checkedReapAmount(existingReapKey, outpoint, oldExpiryKey); err != nil {
			return err
		}
		existingReapKey = append([]byte(nil), existingReapKey...)
		if bytes.Equal(existing, encodedExpiryKey) &&
			bytes.Equal(existingReapKey, reapKey) {

			return nil
		}
		if err := outpointBucket.Delete(encodedOutpoint); err != nil {
			return fmt.Errorf("failed to replace outpoint mapping: %w", err)
		}
		if err := expiryBucket.Delete(oldCompositeKey); err != nil {
			return fmt.Errorf("failed to replace expiry mapping: %w", err)
		}
		if err := reapOutpointBucket.Delete(encodedOutpoint); err != nil {
			return fmt.Errorf("failed to replace outpoint REAP mapping: %w", err)
		}
		if err := reapBucket.Delete(existingReapKey); err != nil {
			return fmt.Errorf("failed to replace REAP mapping: %w", err)
		}
		if err := stats.recordRemoval(dbTx, expiryBucket, oldExpiryKey); err != nil {
			return err
		}
		if err := stats.checkCounts(); err != nil {
			return err
		}
	}

	if stats.totalUTXOs == math.MaxUint64 {
		return database.Error{ErrorCode: database.ErrCorruption, Description: "expiry index output counter overflow"}
	}
	// New outputs and replacements must own all four rows. Bulk rebuilds
	// start with empty buckets and check for duplicate outpoints above.
	if updateStats && (reapOutpointBucket.Get(encodedOutpoint) != nil ||
		expiryBucket.Get(compositeKey) != nil || reapBucket.Get(reapKey) != nil) {
		return database.Error{ErrorCode: database.ErrCorruption,
			Description: fmt.Sprintf("incomplete mapping for expiry output %s", outpoint)}
	}
	newExpiryKey := updateStats && !expiryPrefixExists(expiryBucket, expiryKey)

	if err := outpointBucket.Put(encodedOutpoint, encodedExpiryKey); err != nil {
		return fmt.Errorf("failed to store outpoint mapping: %w", err)
	}

	if err := expiryBucket.Put(compositeKey, emptyIndexValue); err != nil {
		return fmt.Errorf("failed to store expiry mapping: %w", err)
	}

	if err := reapBucket.Put(reapKey, emptyIndexValue); err != nil {
		return fmt.Errorf("failed to store REAP strict mapping: %w", err)
	}
	if err := reapOutpointBucket.Put(encodedOutpoint, reapKey); err != nil {
		return fmt.Errorf("failed to store outpoint REAP strict mapping: %w", err)
	}

	if updateStats {
		stats.totalUTXOs++
		if newExpiryKey {
			stats.totalExpiryKeys++
		}
		if err := dbPutIndexStats(dbTx, stats); err != nil {
			return fmt.Errorf("failed to update index stats: %w", err)
		}
	}

	return nil
}

// recordRemoval accounts for deleting all four rows of an output. A
// replacement must check the zero transition before writing the new rows.
func (stats *persistedIndexStats) recordRemoval(tx database.Tx, bucket database.Bucket, expiryKey uint64) error {
	stats.totalUTXOs--
	if !expiryPrefixExists(bucket, expiryKey) {
		stats.totalExpiryKeys--
	}
	if stats.totalUTXOs == 0 {
		return checkEmptyMappings(tx)
	}
	return nil
}

func expiryPrefixExists(expiryBucket database.Bucket, expiryKey uint64) bool {
	prefix := expiryCompositePrefix(expiryKey)
	// A reorganization can add and remove many outputs in one transaction.
	// Prefer a bounded lookup when the database provides one.
	if b, ok := expiryBucket.(interface{ HasKeyPrefix([]byte) bool }); ok {
		return b.HasKeyPrefix(prefix)
	}
	cursor := expiryBucket.Cursor()
	return cursor.Seek(prefix) && bytes.HasPrefix(cursor.Key(), prefix)
}

// connectTxOut adds a new UTXO to the expiry index
func (idx *ExpiryIndex) connectTxOut(dbTx database.Tx, outpoint *wire.OutPoint,
	createHeight int32, amounts ...int64) error {
	if !idx.shouldIndexCreateHeight(createHeight) {
		return nil
	}

	// Calculate the expiry key for this UTXO
	expiryKey := idx.expiryParams.CalculateExpiryKey(createHeight)
	return putTxOutMapping(dbTx, outpoint, expiryKey, amounts...)
}

func (idx *ExpiryIndex) shouldIndexCreateHeight(createHeight int32) bool {
	// Bitcoin consensus treats the genesis coinbase as unspendable, so it must
	// not become an expiry or REAP candidate even when StartScanHeight is zero.
	return createHeight > 0 && createHeight >= idx.expiryParams.StartScanHeight
}

// disconnectTxOut removes a UTXO from the expiry index
func (idx *ExpiryIndex) disconnectTxOut(dbTx database.Tx, outpoint *wire.OutPoint) error {
	return idx.removeIndexedOutput(dbTx, outpoint, nil, nil, nil)
}

// removeIndexedOutput removes an indexed output. For a spend, createdIn is
// nil because the input may predate indexing. During rollback, the caller
// passes the block that created the output so we can verify its mapping.
func (idx *ExpiryIndex) removeIndexedOutput(dbTx database.Tx, outpoint *wire.OutPoint,
	mh *MuHash, createdIn *btcutil.Block, output *wire.TxOut) error {

	encodedOutpoint := encodeOutPoint(outpoint)

	// Get the expiry key for this outpoint
	outpointBucket := dbTx.Metadata().Bucket(bktOutpoint2Expiry)
	if outpointBucket == nil {
		return fmt.Errorf("outpoint-to-expiry bucket does not exist")
	}

	encodedExpiryKey := outpointBucket.Get(encodedOutpoint)
	if encodedExpiryKey == nil {
		// Disconnecting an overwrite does not restore the original.
		// A deeper rollback therefore has nothing left to subtract.
		if createdIn == nil || (idx.params.Net == wire.ObtcMainNet &&
			blockchain.IsBIP30Original(createdIn, *outpoint)) {
			// Pre-index spends and earlier overwrites have no mapping
			// in either direction. A remaining REAP entry would survive
			// this spend and later be offered as a live output.
			return checkDisputedMapping(dbTx, outpoint)
		}
		return fmt.Errorf("inconsistent index: missing expiry mapping for output created at height %d", createdIn.Height())
	}

	expiryKey, err := decodeExpiryKey(encodedExpiryKey)
	if err != nil {
		return fmt.Errorf("failed to decode expiry key: %w", err)
	}
	if createdIn != nil {
		expected := idx.expiryParams.CalculateExpiryKey(createdIn.Height())
		if expiryKey != expected {
			return fmt.Errorf("inconsistent index: unexpected expiry key %d for output created at height %d, want %d",
				expiryKey, createdIn.Height(), expected)
		}
	}

	expiryBucket := dbTx.Metadata().Bucket(bktExpiry2Outpoints)
	if expiryBucket == nil {
		return fmt.Errorf("expiry-to-outpoints bucket does not exist")
	}

	reapBucket := dbTx.Metadata().Bucket(bktReapStrictCandidates)
	if reapBucket == nil {
		return fmt.Errorf("REAP strict candidate bucket does not exist")
	}

	reapOutpointBucket := dbTx.Metadata().Bucket(bktOutpoint2ReapStrict)
	if reapOutpointBucket == nil {
		return fmt.Errorf("outpoint-to-REAP-strict bucket does not exist")
	}

	compositeKey := encodeExpiryOutpointCompositeKey(expiryKey, outpoint)
	if existingValue := expiryBucket.Get(compositeKey); existingValue == nil {
		return fmt.Errorf("inconsistent index: expiry composite key %x not found", compositeKey)
	}

	reapKey := reapOutpointBucket.Get(encodedOutpoint)
	if reapKey == nil {
		return fmt.Errorf("inconsistent index: REAP strict key for outpoint %s not found", outpoint)
	}
	amount, err := checkedReapAmount(reapKey, outpoint, expiryKey)
	if err != nil {
		return err
	}
	if output != nil && amount != output.Value {
		return fmt.Errorf("inconsistent REAP amount for %s: got %d, want %d", outpoint, amount, output.Value)
	}
	reapKey = append([]byte(nil), reapKey...)
	if existingValue := reapBucket.Get(reapKey); existingValue == nil {
		return fmt.Errorf("inconsistent index: REAP strict composite key %x not found", reapKey)
	}

	stats, err := statsForUpdate(dbTx)
	if err != nil {
		return err
	}

	if err := outpointBucket.Delete(encodedOutpoint); err != nil {
		return fmt.Errorf("failed to delete outpoint mapping: %w", err)
	}
	if err := expiryBucket.Delete(compositeKey); err != nil {
		return fmt.Errorf("failed to delete expiry mapping: %w", err)
	}
	if err := reapOutpointBucket.Delete(encodedOutpoint); err != nil {
		return fmt.Errorf("failed to delete outpoint REAP strict mapping: %w", err)
	}
	if err := reapBucket.Delete(reapKey); err != nil {
		return fmt.Errorf("failed to delete REAP strict mapping: %w", err)
	}

	if err := stats.recordRemoval(dbTx, expiryBucket, expiryKey); err != nil {
		return err
	}
	if err := dbPutIndexStats(dbTx, stats); err != nil {
		return fmt.Errorf("failed to update index stats: %w", err)
	}

	if mh != nil {
		mh.Remove(computeEntryData(outpoint, expiryKey))
	}
	return nil
}

// isCommitmentActive returns true if the expiry commitment is mandatory
// at the given block height.
func (idx *ExpiryIndex) isCommitmentActive(height int32) bool {
	h := idx.expiryParams.ExpiryCommitmentEnableAtHeight
	return h > 0 && height >= h
}

// CheckTemplateCommitment validates a proposal against a single parent
// snapshot. The caller has checked the coinbase and derived the height
// from the chain tip. A serialized proposal carries no btcutil height.
func (idx *ExpiryIndex) CheckTemplateCommitment(block *btcutil.Block, height int32) error {
	if !idx.isCommitmentActive(height) {
		return nil
	}
	snapshot, err := idx.GetAccumulatorSnapshot()
	if err != nil {
		return err
	}
	parent := block.MsgBlock().Header.PrevBlock
	if snapshot.TipHeight != height-1 || snapshot.TipHash != parent {
		return fmt.Errorf("expiry index at %d/%v does not match proposal parent %d/%v",
			snapshot.TipHeight, snapshot.TipHash, height-1, parent)
	}
	return checkCoinbaseCommitment(block.Transactions()[0], height, snapshot.Root)
}

// validateExpiryCommitment checks the expiry commitment in the coinbase
// transaction against the expected pre-state root.
//
// Before the activation height, this is a no-op. After activation, blocks
// must contain exactly one valid expiry commitment matching the expected root.
func (idx *ExpiryIndex) validateExpiryCommitment(
	block *btcutil.Block, expectedRoot [AccumulatorDigestSize]byte) error {

	blockHeight := block.Height()
	if !idx.isCommitmentActive(blockHeight) {
		return nil
	}

	return checkCoinbaseCommitment(block.Transactions()[0], blockHeight, expectedRoot)
}

func checkCoinbaseCommitment(coinbaseTx *btcutil.Tx, blockHeight int32,
	expectedRoot [AccumulatorDigestSize]byte) error {

	// Check for duplicate commitments.
	if CountExpiryCommitments(coinbaseTx) > 1 {
		return blockchain.RuleError{
			ErrorCode:   blockchain.ErrBadExpiryCommitmentDuplicate,
			Description: fmt.Sprintf("block %d has multiple expiry commitments", blockHeight),
		}
	}

	// Extract the commitment.
	version, root, found := ExtractExpiryCommitment(coinbaseTx)
	if !found {
		return blockchain.RuleError{
			ErrorCode:   blockchain.ErrBadExpiryCommitmentMissing,
			Description: fmt.Sprintf("block %d missing required expiry commitment", blockHeight),
		}
	}

	// Check version.
	if version != ExpiryCommitmentVersion {
		return blockchain.RuleError{
			ErrorCode: blockchain.ErrBadExpiryCommitmentFormat,
			Description: fmt.Sprintf("block %d has unsupported expiry commitment version %d",
				blockHeight, version),
		}
	}

	// Compare root.
	if root != expectedRoot {
		return blockchain.RuleError{
			ErrorCode: blockchain.ErrBadExpiryCommitmentMismatch,
			Description: fmt.Sprintf("block %d expiry commitment mismatch: "+
				"coinbase=%x, expected=%x", blockHeight, root, expectedRoot),
		}
	}

	return nil
}

// GetAccumulatorSnapshot returns the current accumulator root together with the
// indexed tip it corresponds to. Mining uses this to avoid building a block on
// one tip while embedding a root for another.
func (idx *ExpiryIndex) GetAccumulatorSnapshot() (AccumulatorSnapshot, error) {
	var snapshot AccumulatorSnapshot
	if idx.disabled {
		return snapshot, fmt.Errorf("expiry index is disabled")
	}
	err := idx.db.View(func(dbTx database.Tx) error {
		if sharedutxo.Active(dbTx) {
			var err error
			snapshot, err = sharedSnapshot(dbTx)
			return err
		}
		mh, err := dbGetAccumulatorState(dbTx)
		if err != nil {
			return err
		}
		snapshot.Root = mh.Digest()
		snapshot.TipHeight, err = checkedTipHeight(dbTx)
		if err != nil {
			return err
		}
		snapshot.TipHash, err = checkedTipHash(dbTx, snapshot.TipHeight)
		if err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return AccumulatorSnapshot{}, err
	}
	idx.devLogf("ExpiryIndex snapshot tipHeight=%d tipHash=%s root=%x",
		snapshot.TipHeight, snapshot.TipHash, snapshot.Root)
	return snapshot, nil
}

// GetAccumulatorDigest returns the current MuHash digest (Root at current tip).
func (idx *ExpiryIndex) GetAccumulatorDigest() ([AccumulatorDigestSize]byte, error) {
	snapshot, err := idx.GetAccumulatorSnapshot()
	if err != nil {
		return [AccumulatorDigestSize]byte{}, err
	}
	return snapshot.Root, nil
}

// ReapPrefixTipHeight returns the indexed chain tip height represented by the
// REAP prefix source.
func (idx *ExpiryIndex) ReapPrefixTipHeight() (int32, error) {
	if idx.disabled {
		return -1, fmt.Errorf("expiry index is disabled")
	}

	var tipHeight int32
	err := idx.db.View(func(dbTx database.Tx) error {
		var err error
		tipHeight, err = checkedTipHeight(dbTx)
		return err
	})
	if err != nil {
		return -1, err
	}
	return tipHeight, nil
}

// ReapPrefixCandidates returns the canonical prefix of globally expired live
// UTXOs at blockHeight.  The returned order matches REAP consensus ordering:
// expiry key, amount, transaction hash bytes, then output index.
func (idx *ExpiryIndex) ReapPrefixCandidates(blockHeight int32,
	limit int) ([]blockchain.ReapPrefixCandidate, error) {

	if idx.disabled {
		return nil, fmt.Errorf("expiry index is disabled")
	}
	if limit <= 0 || blockHeight < 0 {
		return nil, nil
	}
	if idx.sharedQueries != nil {
		return idx.sharedQueries.read(idx.db, blockHeight, limit)
	}

	var results []blockchain.ReapPrefixCandidate
	err := idx.db.View(func(dbTx database.Tx) error {
		var err error
		results, err = reapPrefixCandidates(dbTx, blockHeight, limit)
		return err
	})
	if err != nil {
		return nil, err
	}
	idx.devLogf("ExpiryIndex REAP prefix height=%d limit=%d results=%d",
		blockHeight, limit, len(results))
	return results, nil
}

// Read through the caller's transaction so a reorg can check the global
// prefix of the proposed parent instead of the current committed chain.
func reapPrefixCandidates(tx database.Tx, blockHeight int32, limit int) ([]blockchain.ReapPrefixCandidate, error) {
	if limit <= 0 || blockHeight < 0 {
		return nil, nil
	}
	if sharedutxo.Active(tx) {
		return sharedPrefix(tx, blockHeight, limit)
	}
	m, err := readIndexMappings(tx)
	if err != nil {
		return nil, err
	}
	var results []blockchain.ReapPrefixCandidate
	cursor := m.forward.Cursor()
	for ok := cursor.First(); ok; ok = cursor.Next() {
		key := cursor.Key()
		if key == nil {
			break
		}
		expiryKey, amount, op, err := decodeReapStrictCompositeKey(key)
		if err != nil {
			return nil, fmt.Errorf("failed to decode REAP strict composite key: %w", err)
		}
		if expiryKey > uint64(blockHeight) {
			break
		}
		if err := m.checkCandidate(key, expiryKey, op); err != nil {
			return nil, err
		}
		results = append(results, blockchain.ReapPrefixCandidate{
			OutPoint: *op, ExpiryKey: expiryKey, Amount: amount,
		})
		if len(results) == limit {
			break
		}
	}
	return results, nil
}

// ScanExpiringUTXOs scans for UTXOs expiring within the specified range.
// This method is used by RPC calls to find UTXOs approaching expiration.
func (idx *ExpiryIndex) ScanExpiringUTXOs(fromKey, toKey uint64,
	maxResults int, startAfter *wire.OutPoint) ([]*ExpiringUTXO, bool, error) {

	var results []*ExpiringUTXO
	hasMore, err := idx.scanExpiringUTXOs(fromKey, toKey, maxResults, startAfter,
		nil, func(_ database.Tx, row ExpiringUTXO, _ *int64) error {
			results = append(results, &row)
			return nil
		})
	if err != nil {
		return nil, false, err
	}
	return results, hasMore, nil
}

// scanExpiringUTXOs keeps both scan variants on the same exclusive cursor and
// lets callers resolve related data in the same read transaction.
func (idx *ExpiryIndex) scanExpiringUTXOs(fromKey, toKey uint64,
	maxResults int, startAfter *wire.OutPoint, checkTip func(database.Tx) error,
	visit func(database.Tx, ExpiringUTXO, *int64) error) (bool, error) {

	if idx.disabled {
		return false, fmt.Errorf("expiry index is disabled")
	}
	if maxResults <= 0 {
		return false, nil
	}

	var scanned int
	var hasMore bool
	var publish func()

	err := idx.db.View(func(dbTx database.Tx) error {
		if checkTip != nil {
			if err := checkTip(dbTx); err != nil {
				return err
			}
		}
		if sharedutxo.Active(dbTx) {
			var err error
			hasMore, publish, err = idx.sharedQueries.scanRPC(dbTx, fromKey, toKey, maxResults, startAfter, visit)
			return err
		}
		expiryBucket := dbTx.Metadata().Bucket(bktExpiry2Outpoints)
		if expiryBucket == nil {
			return fmt.Errorf("expiry-to-outpoints bucket does not exist")
		}

		cursor := expiryBucket.Cursor()

		var (
			found   bool
			seekKey []byte
		)
		if startAfter != nil {
			seekKey = encodeExpiryOutpointCompositeKey(fromKey, startAfter)
			found = cursor.Seek(seekKey)
			if found && bytes.Equal(cursor.Key(), seekKey) {
				found = cursor.Next()
			}
		} else {
			seekKey = expiryCompositePrefix(fromKey)
			found = cursor.Seek(seekKey)
		}

		for found {
			key := cursor.Key()
			if key == nil {
				break
			}

			expiryKey, outpoint, err := decodeExpiryOutpointCompositeKey(key)
			if err != nil {
				return fmt.Errorf("failed to decode expiry composite key: %w", err)
			}
			if expiryKey > toKey {
				break
			}
			if scanned >= maxResults {
				hasMore = true
				break
			}

			row := ExpiringUTXO{OutPoint: *outpoint, ExpiryKey: expiryKey}
			if err := visit(dbTx, row, nil); err != nil {
				return err
			}
			scanned++

			found = cursor.Next()
		}

		return nil
	})

	if err == nil {
		if publish != nil {
			publish()
		}
		idx.devLogf("ExpiryIndex scan from=%d to=%d max=%d startAfter=%v results=%d hasMore=%t",
			fromKey, toKey, maxResults, startAfter, scanned, hasMore)
	}
	return hasMore, err
}

func compareOutPoint(a, b *wire.OutPoint) int {
	if a.Hash != b.Hash {
		for i := chainhash.HashSize - 1; i >= 0; i-- {
			switch {
			case a.Hash[i] < b.Hash[i]:
				return -1
			case a.Hash[i] > b.Hash[i]:
				return 1
			}
		}
	}
	switch {
	case a.Index < b.Index:
		return -1
	case a.Index > b.Index:
		return 1
	default:
		return 0
	}
}

// findOutPointStartIndex returns the first index whose outpoint is greater than startAfter.
func findOutPointStartIndex(outpoints []*wire.OutPoint, startAfter *wire.OutPoint) int {
	if startAfter == nil || len(outpoints) == 0 {
		return 0
	}
	low := 0
	high := len(outpoints)
	for low < high {
		mid := (low + high) / 2
		if compareOutPoint(outpoints[mid], startAfter) <= 0 {
			low = mid + 1
		} else {
			high = mid
		}
	}
	return low
}

// GetStats returns statistics about the expiry index using persisted counters.
// The read cost is constant regardless of the number of indexed UTXOs.
func (idx *ExpiryIndex) GetStats() (*ExpiryIndexStats, error) {
	stats, _, err := idx.readStats(false)
	return stats, err
}

// GetStatsWithTip reads the counters and their block hash from one
// database snapshot. Disabled and newly created empty indexes have no
// block hash. Use GetStats for offline inspection of unfinished batches.
func (idx *ExpiryIndex) GetStatsWithTip() (*ExpiryIndexStats, chainhash.Hash, error) {
	return idx.readStats(true)
}

func (idx *ExpiryIndex) readStats(includeHash bool) (*ExpiryIndexStats, chainhash.Hash, error) {
	if idx.disabled {
		return &ExpiryIndexStats{Disabled: true}, chainhash.Hash{}, nil
	}

	var stats ExpiryIndexStats
	var tip chainhash.Hash

	err := idx.db.View(func(dbTx database.Tx) error {
		tipHeight, err := checkedTipHeight(dbTx)
		if err != nil {
			return err
		}
		if includeHash {
			tip, err = checkedTipHash(dbTx, tipHeight)
			if err != nil {
				return err
			}
			if tipHeight == -1 {
				stats.TipHeight = tipHeight
				return checkEmptyIndexTip(dbTx)
			}
		}
		persisted, initialized, err := dbGetIndexStats(dbTx)
		if err != nil {
			return err
		}
		if !initialized {
			return fmt.Errorf("persisted expiry index stats are not initialized")
		}
		if includeHash {
			// A live snapshot must agree with the presence of rows in
			// all four mappings. Check only the first key in each so the
			// full count audit stays an offline operation.
			if err := checkMappingPresence(dbTx, persisted, true); err != nil {
				return err
			}
		}
		stats, err = makeExpiryIndexStats(tipHeight, persisted)
		return err
	})

	if err != nil {
		return nil, chainhash.Hash{}, err
	}
	return &stats, tip, nil
}

// AuditStats performs a full scan of the index and verifies that the persisted
// counters match its contents.  It is intentionally expensive and is meant for
// startup migration, offline audits, and tests rather than routine RPC use.
func (idx *ExpiryIndex) AuditStats() (*ExpiryIndexStats, error) {
	if idx.disabled {
		return &ExpiryIndexStats{Disabled: true}, nil
	}

	var audited ExpiryIndexStats
	err := idx.db.View(func(dbTx database.Tx) error {
		if sharedutxo.Active(dbTx) {
			var err error
			audited, err = idx.auditShared(dbTx)
			return err
		}
		tipHeight, err := checkedTipHeight(dbTx)
		if err != nil {
			return err
		}
		persisted, initialized, err := dbGetIndexStats(dbTx)
		if err != nil {
			return err
		}
		if !initialized {
			return fmt.Errorf("persisted expiry index stats are not initialized")
		}
		scanned, err := scanIndexStats(dbTx, nil)
		if err != nil {
			return err
		}
		if scanned != persisted {
			return fmt.Errorf("expiry index stats mismatch: persisted=(utxos=%d expiry_keys=%d) scanned=(utxos=%d expiry_keys=%d)",
				persisted.totalUTXOs, persisted.totalExpiryKeys,
				scanned.totalUTXOs, scanned.totalExpiryKeys)
		}
		if err := auditStrictMappings(dbTx, scanned.totalUTXOs, nil); err != nil {
			return err
		}
		audited, err = makeExpiryIndexStats(tipHeight, scanned)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &audited, nil
}

func makeExpiryIndexStats(tipHeight int32,
	persisted persistedIndexStats) (ExpiryIndexStats, error) {

	maxInt := uint64(^uint(0) >> 1)
	if persisted.totalUTXOs > maxInt || persisted.totalExpiryKeys > maxInt {
		return ExpiryIndexStats{}, fmt.Errorf("expiry index stats exceed platform int range")
	}
	return ExpiryIndexStats{
		TipHeight:       tipHeight,
		TotalUTXOs:      int(persisted.totalUTXOs),
		TotalExpiryKeys: int(persisted.totalExpiryKeys),
	}, nil
}

func scanIndexStats(dbTx database.Tx, interrupt <-chan struct{}) (persistedIndexStats, error) {
	const progressInterval = uint64(10_000_000)
	started := time.Now()
	var stats persistedIndexStats
	outpointBucket := dbTx.Metadata().Bucket(bktOutpoint2Expiry)
	if outpointBucket == nil {
		return stats, fmt.Errorf("outpoint-to-expiry bucket does not exist")
	}
	cursor := outpointBucket.Cursor()
	for found := cursor.First(); found; found = cursor.Next() {
		if isInterruptRequested(interrupt) {
			return stats, ErrRebuildInterrupted
		}
		if len(cursor.Key()) != outPointEncodedSize {
			return stats, fmt.Errorf("invalid outpoint key length: got %d, expected %d",
				len(cursor.Key()), outPointEncodedSize)
		}
		if len(cursor.Value()) != expiryKeyEncodedSize {
			return stats, fmt.Errorf("invalid outpoint expiry value length: got %d, expected %d",
				len(cursor.Value()), expiryKeyEncodedSize)
		}
		stats.totalUTXOs++
		if stats.totalUTXOs%progressInterval == 0 {
			log.Infof("ExpiryIndex: stats audit scanned %d outpoint mappings in %s",
				stats.totalUTXOs, time.Since(started).Round(time.Second))
		}
	}

	expiryBucket := dbTx.Metadata().Bucket(bktExpiry2Outpoints)
	if expiryBucket == nil {
		return stats, fmt.Errorf("expiry-to-outpoints bucket does not exist")
	}
	var (
		expiryEntries uint64
		lastExpiry    uint64
		haveExpiry    bool
	)
	cursor = expiryBucket.Cursor()
	for found := cursor.First(); found; found = cursor.Next() {
		if isInterruptRequested(interrupt) {
			return stats, ErrRebuildInterrupted
		}
		key := cursor.Key()
		if len(key) != expiryOutpointCompositeKeySize {
			return stats, fmt.Errorf("invalid expiry composite key length: got %d, expected %d",
				len(key), expiryOutpointCompositeKeySize)
		}
		expiryKey, err := decodeExpiryKey(key[:expiryKeyEncodedSize])
		if err != nil {
			return stats, fmt.Errorf("failed to decode expiry key prefix: %w", err)
		}
		if !haveExpiry || expiryKey != lastExpiry {
			stats.totalExpiryKeys++
			lastExpiry = expiryKey
			haveExpiry = true
		}
		expiryEntries++
		if expiryEntries%progressInterval == 0 {
			log.Infof("ExpiryIndex: stats audit scanned %d expiry mappings in %s",
				expiryEntries, time.Since(started).Round(time.Second))
		}
	}
	if expiryEntries != stats.totalUTXOs {
		return stats, fmt.Errorf("inconsistent index entry counts: outpoint mappings=%d expiry mappings=%d",
			stats.totalUTXOs, expiryEntries)
	}
	return stats, nil
}

// migrateIndexStats is only used when both counters are absent. A matching
// count in the two expiry buckets does not establish that the ordered REAP
// candidates and reverse mappings agree. Verify them in the same transaction
// before publishing the counters that mark migration complete.
func migrateIndexStats(dbTx database.Tx, interrupt <-chan struct{}) error {
	if isInterruptRequested(interrupt) {
		return ErrRebuildInterrupted
	}
	stats, err := scanIndexStats(dbTx, interrupt)
	if err != nil {
		return err
	}
	if err := auditStrictMappings(dbTx, stats.totalUTXOs, interrupt); err != nil {
		return err
	}
	if isInterruptRequested(interrupt) {
		return ErrRebuildInterrupted
	}
	if err := dbPutIndexStats(dbTx, stats); err != nil {
		return err
	}
	if isInterruptRequested(interrupt) {
		return ErrRebuildInterrupted
	}
	return nil
}

func (idx *ExpiryIndex) ensurePersistedStats() error {
	var initialized bool
	if err := idx.db.View(func(dbTx database.Tx) error {
		_, found, err := dbGetIndexStats(dbTx)
		initialized = found
		return err
	}); err != nil {
		// A managed view can report the marker alongside a failed
		// metadata read. Only a clean marker permits further deletes.
		if errors.Is(err, errIndexClearing) && errutil.SingleCause(err) && !database.IsStorageError(err) {
			return clearExpiryDataBatches(idx.db, idx.interrupt, defaultClearBatchSize, true)
		}
		return err
	}
	if initialized {
		return nil
	}

	started := time.Now()
	log.Infof("ExpiryIndex: migrating legacy statistics with a one-time full index audit")
	err := idx.db.Update(func(dbTx database.Tx) error {
		_, found, err := dbGetIndexStats(dbTx)
		if err != nil {
			return err
		}
		if found {
			return nil
		}
		return migrateIndexStats(dbTx, idx.interrupt)
	})
	if err != nil {
		return err
	}
	log.Infof("ExpiryIndex: persisted statistics migration completed in %s",
		time.Since(started).Round(time.Millisecond))
	return nil
}

// ExpiringUTXO represents a UTXO that is scheduled to expire
type ExpiringUTXO struct {
	OutPoint  wire.OutPoint
	ExpiryKey uint64
}

// ExpiryIndexStats contains statistics about the expiry index
type ExpiryIndexStats struct {
	Disabled        bool
	TipHeight       int32
	TotalUTXOs      int
	TotalExpiryKeys int
}

// The only allowed negative source height is the empty-chain marker.
func checkRebuildHeight(height int32) error {
	if height < -1 {
		return fmt.Errorf("%w: invalid source height %d", errRebuildSnapshot, height)
	}
	return nil
}

// smartRebuild determines the optimal strategy for building/updating the index
func (idx *ExpiryIndex) smartRebuild(indexTipHeight int32) error {
	chainTipHeight := idx.getChainTipHeight()
	if err := checkRebuildHeight(chainTipHeight); err != nil {
		return err
	}

	// Calculate the lag between index and chain
	lag := int64(chainTipHeight) - int64(indexTipHeight)
	_, pinned := idx.chain.(snapshotChainAccessor)
	_, amounts := idx.chain.(amountAwareChainAccessor)

	// Choose rebuild strategy based on lag
	const fastRebuildThreshold = 1000 // blocks

	if indexTipHeight == -1 {
		// First time initialization - check if we can use fast rebuild
		log.Infof("ExpiryIndex: First initialization, checking for fast rebuild option")
		return idx.tryFastRebuildOrFallback(chainTipHeight)
	} else if lag > fastRebuildThreshold && (pinned || amounts) {
		// Keep the durable prefix when the source cannot supply amounts.
		log.Infof("ExpiryIndex: Significant lag detected (%d blocks), using fast rebuild", lag)
		return idx.tryFastRebuildOrFallback(chainTipHeight)
	} else if lag > 0 {
		// The manager checks for orphan tips after Init. Do not mask an
		// orphan by appending blocks from the new branch before rollback.
		if source, ok := idx.chain.(interface {
			MainChainHasBlock(*chainhash.Hash) bool
		}); ok {
			hash, _, err := idx.IndexTip()
			if err != nil {
				return err
			}
			if !source.MainChainHasBlock(hash) {
				log.Infof("ExpiryIndex: deferring detached tip %v to index manager", hash)
				return nil
			}
		}

		log.Infof("ExpiryIndex: Using incremental catch-up for %d blocks", lag)
		return idx.incrementalCatchUp(indexTipHeight, chainTipHeight)
	}

	// Index is up to date
	log.Debugf("ExpiryIndex: Already up to date at height %d", indexTipHeight)
	return nil
}

// tryFastRebuildOrFallback attempts fast UTXO-based rebuild, falls back to incremental
func (idx *ExpiryIndex) tryFastRebuildOrFallback(chainTipHeight int32) error {
	// Try fast rebuild first
	err := idx.fastRebuildFromUTXO(chainTipHeight)
	if err == nil {
		log.Infof("ExpiryIndex: Fast rebuild completed successfully")
		return nil
	}
	// A tip of -1 can coexist with committed batches from a partial build.
	// Never replay over those mappings if clearing the index failed.
	if chainTipHeight < 0 || errors.Is(err, ErrRebuildInterrupted) ||
		errors.Is(err, errRebuildReset) || errors.Is(err, errRebuildSnapshot) {
		return err
	}

	// Replaying history cannot repair a broken source or create room
	// on a full volume. Preserve the error for the node operator.
	if database.IsStorageUnavailable(err) {
		return err
	}

	// Log the fast rebuild failure and fall back
	log.Warnf("ExpiryIndex: Fast rebuild failed (%v), falling back to incremental", err)
	return idx.incrementalCatchUp(-1, chainTipHeight)
}

func (idx *ExpiryIndex) rebuildTip(height int32) (chainhash.Hash, error) {
	block, err := idx.getBlockByHeight(height)
	if err != nil {
		return chainhash.Hash{}, fmt.Errorf("failed to get block hash for height %d: %w", height, err)
	}
	if block == nil || block.Height() != height || idx.chain.BestHeight() != height {
		return chainhash.Hash{}, fmt.Errorf("%w: unexpected expiry rebuild block for height %d", errRebuildSnapshot, height)
	}
	return *block.Hash(), nil
}

// The iterator can lose a visitor error or replace it with a close error.
// Keep both causes so a bad snapshot cannot look like a completed scan.
func scanResult(visitErr, sourceErr error) error {
	if visitErr == nil || errors.Is(sourceErr, visitErr) {
		return sourceErr
	}
	if sourceErr == nil {
		return visitErr
	}
	return errors.Join(visitErr, sourceErr)
}

// A clean interruption is resumable. Preserve its original cause,
// including any joined I/O failure, without labelling the interruption
// itself as a failed reset or an inconsistent snapshot.
func rebuildFailure(stage, cause error) error {
	if errors.Is(cause, ErrRebuildInterrupted) {
		return cause
	}
	return fmt.Errorf("%w: %w", stage, cause)
}

// fastRebuildFromUTXO rebuilds from an amount-aware UTXO snapshot.
func (idx *ExpiryIndex) fastRebuildFromUTXO(chainTipHeight int32) error {
	if err := idx.requireChain(); err != nil {
		return err
	}
	if idx.interruptRequested() {
		return ErrRebuildInterrupted
	}

	if err := checkRebuildHeight(chainTipHeight); err != nil {
		return err
	}
	if best := idx.chain.BestHeight(); best != chainTipHeight {
		return fmt.Errorf("%w: source height %d changed to %d", errRebuildSnapshot, chainTipHeight, best)
	}

	startTime := time.Now()
	processed := 0
	expiryKeys := make(map[uint64]struct{})

	log.Infof("ExpiryIndex: Starting fast rebuild from UTXO set")

	snapshot, pinned := idx.chain.(snapshotChainAccessor)
	amounts, haveAmounts := idx.chain.(amountAwareChainAccessor)
	if !pinned && !haveAmounts {
		// Prepare a clean genesis replay without claiming a snapshot
		// writer. A height-only source cannot populate ordered amounts.
		if err := clearExpiryIndexBucketsBatched(idx.db, idx.interrupt); err != nil {
			return rebuildFailure(errRebuildReset, err)
		}
		idx.curTipHeight = -1
		return fmt.Errorf("fast expiry rebuild requires UTXO amounts")
	}

	writer := newRebuildWriter(idx.db, idx.interrupt, false)
	resetToEmpty := func(logPrefix string, cause error) error {
		log.Warnf("%s: %v", logPrefix, cause)
		clearErr := writer.discard(errors.Is(cause, ErrRebuildInterrupted))
		if clearErr != nil {
			return fmt.Errorf("%w: %w (original rebuild error: %w)", errRebuildReset, clearErr, cause)
		}
		return cause
	}

	// Clear existing index data then repopulate from the UTXO set.
	// If repopulation fails partway through, we re-clear the index so that
	// the next startup triggers a clean full rebuild rather than leaving a
	// partially-populated index that looks valid.
	// Amount-only accessors cannot identify a scan's tip themselves.
	// Capture it before clearing the old index and check it again after
	// the scan. A pinned accessor supplies the exact tip it walked.
	var snapshotHash chainhash.Hash
	var err error
	if pinned || chainTipHeight >= 0 {
		snapshotHash, err = idx.rebuildTip(chainTipHeight)
		if err != nil {
			return rebuildFailure(errRebuildSnapshot, err)
		}
	}
	if pinned {
		// Check the node checkpoint in the same writer that invalidates
		// the index. A read before waiting for that writer can go stale.
		err = writer.reset(func(tx database.Tx) error {
			if !blockchain.HasChainState(tx) {
				return nil
			}
			if err := blockchain.VerifyUTXOCheckpoint(tx, chainTipHeight, snapshotHash); err != nil {
				return rebuildFailure(errRebuildSnapshot, err)
			}
			return nil
		})
	} else {
		err = writer.fastClear(defaultClearBatchSize)
	}
	if err != nil {
		if errors.Is(err, errRebuildSnapshot) {
			return err
		}
		return rebuildFailure(errRebuildReset, err)
	}
	idx.curTipHeight = -1

	// Iterate all UTXOs and add qualifying entries, building the
	// MuHash accumulator in memory alongside the index.
	mh := NewMuHash()
	batch := make([]rebuildBatchEntry, 0, DefaultBatchSize)
	flushBatch := func() error {
		if err := writer.appendBatch(batch, len(expiryKeys)); err != nil {
			return err
		}
		batch = batch[:0]
		return nil
	}

	processUTXO := func(outpoint wire.OutPoint, createHeight int32, amount int64) error {
		if idx.interruptRequested() {
			return ErrRebuildInterrupted
		}
		if err := checkSnapshotUTXO(createHeight, chainTipHeight, amount); err != nil {
			return err
		}
		// Only index UTXOs represented by validation's spendable UTXO set.
		if !idx.shouldIndexCreateHeight(createHeight) {
			return nil
		}

		expiryKey := idx.expiryParams.CalculateExpiryKey(createHeight)
		expiryKeys[expiryKey] = struct{}{}
		mh.Add(computeEntryData(&outpoint, expiryKey))
		batch = append(batch, rebuildBatchEntry{
			outpoint:  outpoint,
			expiryKey: expiryKey,
			amount:    amount,
		})
		processed++
		if len(batch) >= DefaultBatchSize {
			if err := flushBatch(); err != nil {
				return err
			}
		}

		if processed%50000 == 0 {
			elapsed := time.Since(startTime)
			rate := float64(processed) / elapsed.Seconds()
			log.Infof("ExpiryIndex: Processed %d UTXOs (%.0f/s)", processed, rate)
		}
		return nil
	}

	var visitErr, populateErr error
	visit := func(op wire.OutPoint, height int32, amount int64) error {
		if visitErr == nil {
			visitErr = processUTXO(op, height, amount)
		}
		return visitErr
	}
	if pinned {
		snapshotHash, populateErr = snapshot.ForEachUTXOAtTip(chainTipHeight, visit)
		populateErr = scanResult(visitErr, populateErr)
		if populateErr != nil {
			populateErr = rebuildFailure(errRebuildSnapshot, populateErr)
		}
	} else {
		populateErr = amounts.ForEachUTXOWithAmount(visit)
		populateErr = scanResult(visitErr, populateErr)
	}
	if populateErr == nil && idx.interruptRequested() {
		populateErr = ErrRebuildInterrupted
	}
	if populateErr == nil {
		populateErr = flushBatch()
	}
	if populateErr != nil {
		// Re-clear so the index is in a clean empty state rather than
		// partially populated; the next start will retry from scratch.
		return resetToEmpty(
			fmt.Sprintf("ExpiryIndex: fast rebuild failed after %d UTXOs, re-clearing index", processed),
			populateErr,
		)
	}

	// Verify the scanned parent before publishing. The same height may
	// now identify a different fork. Avoid chain calls inside a DB write.
	var tipHash chainhash.Hash
	if chainTipHeight >= 0 {
		tipHash, err = idx.rebuildTip(chainTipHeight)
		if err != nil {
			return resetToEmpty("ExpiryIndex: cannot load rebuild tip", rebuildFailure(errRebuildSnapshot, err))
		}
		if snapshotHash != tipHash {
			return resetToEmpty("ExpiryIndex: chain changed during rebuild", errRebuildSnapshot)
		}
	}
	// Mark index as complete and store the accumulator.
	err = writer.publish(func(dbTx database.Tx) error {
		// A node index shares its DB with the UTXO source. Check
		// again in this write transaction to cover the time between
		// reading the tip and publishing the accumulator.
		if pinned && blockchain.HasChainState(dbTx) {
			if err := blockchain.VerifyUTXOCheckpoint(dbTx, chainTipHeight, tipHash); err != nil {
				return rebuildFailure(errRebuildSnapshot, err)
			}
		}
		if err := dbPutAccumulatorState(dbTx, mh); err != nil {
			return fmt.Errorf("failed to store accumulator: %w", err)
		}
		if err := dbPutAccumulatorTipHash(dbTx, &tipHash); err != nil {
			return fmt.Errorf("failed to store accumulator tip hash: %w", err)
		}
		if err := dbPutTipHeightIndexed(dbTx, chainTipHeight); err != nil {
			return fmt.Errorf("failed to update tip height: %w", err)
		}
		if idx.params.Net == wire.ObtcMainNet {
			if err := dbPutBIP30Stage(dbTx, chainTipHeight); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return resetToEmpty(
			fmt.Sprintf("ExpiryIndex: fast rebuild finalization failed after %d UTXOs, re-clearing index", processed),
			err,
		)
	}
	idx.curTipHeight = chainTipHeight

	elapsed := time.Since(startTime)
	log.Infof("ExpiryIndex: Fast rebuild completed - %d UTXOs in %.2fs (%.0f/s)",
		processed, elapsed.Seconds(), float64(processed)/elapsed.Seconds())

	return nil
}

// incrementalCatchUp processes blocks incrementally to catch up the index
func (idx *ExpiryIndex) incrementalCatchUp(fromHeight, toHeight int32) error {
	if fromHeight >= toHeight {
		return nil
	}
	if idx.interruptRequested() {
		return ErrRebuildInterrupted
	}

	if err := idx.requireChain(); err != nil {
		return err
	}
	parent, tip, err := idx.IndexTip()
	if err != nil {
		return err
	}
	if tip != fromHeight {
		return fmt.Errorf("expiry catch-up requested from %d, persisted tip is %d", fromHeight, tip)
	}

	log.Infof("ExpiryIndex: Incremental catch-up from %d to %d", fromHeight, toHeight)
	startTime := time.Now()

	for height := fromHeight; height < toHeight; {
		height++
		if idx.interruptRequested() {
			return ErrRebuildInterrupted
		}
		// Get block at height
		block, err := idx.getBlockByHeight(height)
		if err != nil {
			return fmt.Errorf("failed to get block at height %d: %w", height, err)
		}

		if block == nil || block.Height() != height {
			return fmt.Errorf("expiry catch-up received an unexpected block at height %d", height)
		}
		if block.MsgBlock().Header.PrevBlock != *parent {
			return fmt.Errorf("expiry catch-up at height %d: parent %v does not match indexed tip %v",
				height, block.MsgBlock().Header.PrevBlock, parent)
		}

		// Read the journal for the exact block we checked. A second
		// height lookup can select a different branch during a reorg.
		stxos, err := idx.chain.FetchSpendJournal(block)
		if err != nil {
			return fmt.Errorf("failed to get spent txouts for height %d: %w", height, err)
		}
		// ConnectBlock updates its receiver before the surrounding
		// transaction commits. Keep that tentative height private.
		pending := *idx
		err = idx.db.Update(func(dbTx database.Tx) error {
			if idx.interruptRequested() {
				return ErrRebuildInterrupted
			}
			// Block and journal reads can outlive the tip we started
			// from. Verify the parent again in the committing transaction.
			if err := idx.CheckIndexTip(dbTx, *parent, height-1); err != nil {
				return err
			}
			if err := pending.ConnectBlock(dbTx, block, stxos); err != nil {
				return err
			}
			if idx.interruptRequested() {
				return ErrRebuildInterrupted
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("failed to connect block %d: %w", height, err)
		}
		idx.curTipHeight = height
		parent = block.Hash()

		// Log progress periodically
		if height%1000 == 0 || height == toHeight {
			elapsed := time.Since(startTime)
			remaining := toHeight - height
			blocksProcessed := int64(height) - int64(fromHeight)
			rate := float64(blocksProcessed) / elapsed.Seconds()
			eta := time.Duration(float64(remaining)/rate) * time.Second

			log.Infof("ExpiryIndex: Progress %d/%d (%.1f blocks/s, ETA: %v)",
				height, toHeight, rate, eta)
		}
	}

	elapsed := time.Since(startTime)
	blocksProcessed := int64(toHeight) - int64(fromHeight)
	log.Infof("ExpiryIndex: Incremental catch-up completed - %d blocks in %.2fs (%.1f blocks/s)",
		blocksProcessed, elapsed.Seconds(), float64(blocksProcessed)/elapsed.Seconds())

	return nil
}

// Helper methods for UTXO access and blockchain interaction

// clearIndexBuckets clears all expiry index data
func (idx *ExpiryIndex) clearIndexBuckets(dbTx database.Tx) error {
	return clearExpiryIndexBuckets(dbTx)
}

// requireChain returns an error if the chain accessor has not been set.
func (idx *ExpiryIndex) requireChain() error {
	if idx.chain == nil {
		return fmt.Errorf("chain accessor not set - call SetChainAccessor first")
	}
	return nil
}

// getChainTipHeight gets the current blockchain tip height.
func (idx *ExpiryIndex) getChainTipHeight() int32 {
	if idx.chain == nil {
		return idx.curTipHeight
	}
	return idx.chain.BestHeight()
}

// getBlockByHeight retrieves a block by its height.
func (idx *ExpiryIndex) getBlockByHeight(height int32) (*btcutil.Block, error) {
	if err := idx.requireChain(); err != nil {
		return nil, err
	}
	return idx.chain.BlockByHeight(height)
}
