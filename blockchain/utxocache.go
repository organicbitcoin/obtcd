// Copyright (c) 2023 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/wire"
)

// mapSlice is a slice of maps for utxo entries.  The slice of maps are needed to
// guarantee that the map will only take up N amount of bytes.  As of v1.20, the
// go runtime will allocate 2^N + few extra buckets, meaning that for large N, we'll
// allocate a lot of extra memory if the amount of entries goes over the previously
// allocated buckets.  A slice of maps allows us to have a better control of how much
// total memory gets allocated by all the maps.
type mapSlice struct {
	// mtx protects against concurrent access for the map slice.
	mtx sync.Mutex

	// maps are the underlying maps in the slice of maps.
	maps []map[wire.OutPoint]*UtxoEntry

	// maxEntries holds the capacity budget of each map. A zero limit
	// identifies the last, growable map used until the next flush.
	maxEntries []int

	// Shared checkpoints discard the read-through map after every block.
	// Keep the full logical budget, but avoid clearing a preallocated
	// maximum-size map on every tip change.
	shared bool

	// maxTotalMemoryUsage is the maximum memory usage in bytes that the state
	// should contain in normal circumstances.
	maxTotalMemoryUsage uint64
}

// length returns the length of all the maps in the map slice added together.
//
// This function is safe for concurrent access.
func (ms *mapSlice) length() int {
	ms.mtx.Lock()
	defer ms.mtx.Unlock()

	var l int
	for _, m := range ms.maps {
		l += len(m)
	}

	return l
}

// size returns the size of all the maps in the map slice added together.
//
// This function is safe for concurrent access.
func (ms *mapSlice) size() int {
	ms.mtx.Lock()
	defer ms.mtx.Unlock()
	return ms.sizeLocked()
}

func (ms *mapSlice) sizeLocked() int {
	var size int
	for i, num := range ms.maxEntries {
		size += calculateRoughMapSize(max(num, len(ms.maps[i])), bucketSize)
	}

	return size
}

// get looks for the outpoint in all the maps in the map slice and returns
// the entry.  nil and false is returned if the outpoint is not found.
//
// This function is safe for concurrent access.
func (ms *mapSlice) get(op wire.OutPoint) (*UtxoEntry, bool) {
	ms.mtx.Lock()
	defer ms.mtx.Unlock()

	var entry *UtxoEntry
	var found bool

	for _, m := range ms.maps {
		entry, found = m[op]
		if found {
			return entry, found
		}
	}

	return nil, false
}

// put puts the outpoint and the entry into one of the maps in the map slice.  If the
// existing maps are all full, it will allocate a new map based on how much memory we
// have left over.  Leftover memory is calculated as:
// maxTotalMemoryUsage - (totalEntryMemory + mapSlice.size())
//
// This function is safe for concurrent access.
func (ms *mapSlice) put(op wire.OutPoint, entry *UtxoEntry, totalEntryMemory uint64) {
	ms.mtx.Lock()
	defer ms.mtx.Unlock()

	ms.storeLocked(op, entry, totalEntryMemory, true)
}

// storeLocked returns the resident entry and whether this call added a key.
// A read-through fill must not overwrite an entry installed by another reader.
// The caller holds ms.mtx throughout insertion and memory accounting.
func (ms *mapSlice) storeLocked(op wire.OutPoint, entry *UtxoEntry, totalEntryMemory uint64, replace bool) (*UtxoEntry, bool) {
	// Look for the key in the maps.
	for i := range ms.maxEntries {
		m := ms.maps[i]
		if current, found := m[op]; found {
			if replace {
				m[op] = entry
				return entry, false
			}
			return current, false
		}
	}

	for i, maxNum := range ms.maxEntries {
		m := ms.maps[i]
		if (maxNum == 0 && !replace) || (maxNum > 0 && len(m) >= maxNum) {
			// Don't try to insert if the map already at max since
			// that'll force the map to allocate double the memory it's
			// currently taking up.
			continue
		}

		m[op] = entry
		return entry, true
	}

	// Database reads may fill existing slots but must not grow the cache.
	// Pending writes still have to be retained until a successful flush.
	if !replace {
		return entry, false
	}

	// We only reach this code if we've failed to insert into the map above as
	// all the current maps were full.  We thus make a new map and insert into
	// it.
	m := ms.makeNewMap(totalEntryMemory)
	m[op] = entry
	return entry, true
}

// delete attempts to delete the given outpoint in all of the maps. No-op if the
// outpoint doesn't exist.
//
// This function is safe for concurrent access.
func (ms *mapSlice) delete(op wire.OutPoint) {
	ms.mtx.Lock()
	defer ms.mtx.Unlock()

	for i := 0; i < len(ms.maps); i++ {
		delete(ms.maps[i], op)
	}
}

// makeNewMap makes and appends the new map into the map slice.
//
// This function is NOT safe for concurrent access and must be called with the
// lock held.
func (ms *mapSlice) makeNewMap(totalEntryMemory uint64) map[wire.OutPoint]*UtxoEntry {
	// Get the size of the leftover memory.
	memSize := ms.maxTotalMemoryUsage - min(ms.maxTotalMemoryUsage, totalEntryMemory)
	for _, maxNum := range ms.maxEntries {
		memSize -= min(memSize, uint64(calculateRoughMapSize(maxNum, bucketSize)))
	}

	// Get a new map that's sized to house inside the leftover memory.
	// -1 on the returned value will make the map allocate half as much total
	// bytes.  This is done to make sure there's still room left for utxo
	// entries to take up.
	// We must still finish the current block when it exceeds the budget.
	// Keep the excess in a single map that is discarded on flush.
	numMaxElements := max(0, calculateMinEntries(int(memSize), bucketSize+avgEntrySize)-1)
	ms.maxEntries = append(ms.maxEntries, numMaxElements)
	ms.maps = append(ms.maps, make(map[wire.OutPoint]*UtxoEntry, numMaxElements))

	return ms.maps[len(ms.maps)-1]
}

// Most shared blocks need only a few thousand cached reads. Recycle that
// space, but release large spikes after scans or unusually busy blocks.
const sharedMapHint = 2048

// deleteMaps clears all entries and retains at most one allocation.
//
// This function is safe for concurrent access.
func (ms *mapSlice) deleteMaps() {
	ms.mtx.Lock()
	defer ms.mtx.Unlock()

	if ms.shared && len(ms.maps[0]) > 4*sharedMapHint {
		ms.maps[0] = make(map[wire.OutPoint]*UtxoEntry, sharedMapHint)
	} else {
		clear(ms.maps[0])
	}
	clear(ms.maps[1:])
	ms.maxEntries = ms.maxEntries[:1]
	ms.maps = ms.maps[:1]
}

const (
	// utxoFlushPeriodicInterval is the interval at which a flush is performed
	// when the flush mode FlushPeriodic is used.  This is used when the initial
	// block download is complete and it's useful to flush periodically in case
	// of unforeseen shutdowns.
	utxoFlushPeriodicInterval = time.Minute * 5
)

// FlushMode is used to indicate the different urgency types for a flush.
type FlushMode uint8

const (
	// FlushRequired is the flush mode that means a flush must be performed
	// regardless of the cache state.  For example right before shutting down.
	FlushRequired FlushMode = iota

	// FlushPeriodic is the flush mode that means a flush can be performed
	// when it would be almost needed.  This is used to periodically signal when
	// no I/O heavy operations are expected soon, so there is time to flush.
	FlushPeriodic

	// FlushIfNeeded is the flush mode that means a flush must be performed only
	// if the cache is exceeding a safety threshold very close to its maximum
	// size.  This is used mostly internally in between operations that can
	// increase the cache size.
	FlushIfNeeded
)

// utxoCache is a cached utxo view in the chainstate of a BlockChain.
type utxoCache struct {
	db database.DB

	// maxTotalMemoryUsage is the maximum memory usage in bytes that the state
	// should contain in normal circumstances.
	maxTotalMemoryUsage uint64

	// cachedEntries keeps the internal cache of the utxo state.  The tfModified
	// flag indicates that the state of the entry (potentially) deviates from the
	// state in the database.  Explicit nil values in the map are used to
	// indicate that the database does not contain the entry.
	cachedEntries    mapSlice
	totalEntryMemory uint64 // Total memory usage in bytes.

	// Below fields are used to indicate when the last flush happened.
	lastFlushHash chainhash.Hash
	lastFlushTime time.Time
}

// newUtxoCache initiates a new utxo cache instance with its memory usage limited
// to the given maximum.
func newUtxoCache(db database.DB, maxTotalMemoryUsage uint64) *utxoCache {
	// While the entry isn't included in the map size, add the average size to the
	// bucket size so we get some leftover space for entries to take up.
	// Retain only the initial allocation on flush, even for a zero budget.
	numMaxElements := max(bucketCnt, calculateMinEntries(int(maxTotalMemoryUsage), bucketSize+avgEntrySize)-1)

	log.Infof("UTXO cache budget: %d MiB", cacheMiB(maxTotalMemoryUsage))

	shared := sharedutxo.Managed(db)
	hint := numMaxElements
	if shared {
		hint = min(hint, sharedMapHint)
	}
	m := make(map[wire.OutPoint]*UtxoEntry, hint)

	return &utxoCache{
		db:                  db,
		maxTotalMemoryUsage: maxTotalMemoryUsage,
		cachedEntries: mapSlice{
			shared:              shared,
			maps:                []map[wire.OutPoint]*UtxoEntry{m},
			maxEntries:          []int{numMaxElements},
			maxTotalMemoryUsage: maxTotalMemoryUsage,
		},
	}
}

// cacheMiB rounds a nonzero byte count up to the nearest MiB.
func cacheMiB(size uint64) uint64 {
	if size == 0 {
		return 0
	}
	return 1 + (size-1)/(1024*1024)
}

// totalMemoryUsage samples both counters under the lock used by concurrent
// read-through fills. The chain lock excludes spend and flush operations.
func (s *utxoCache) totalMemoryUsage() uint64 {
	s.cachedEntries.mtx.Lock()
	defer s.cachedEntries.mtx.Unlock()
	return uint64(s.cachedEntries.sizeLocked()) + s.totalEntryMemory
}

// fetchEntries returns the UTXO entries for the given outpoints.  The function always
// returns as many entries as there are outpoints and the returns entries are in the
// same order as the outpoints.  It returns nil if there is no entry for the outpoint
// in the UTXO set.
//
// The returned entries are NOT safe for concurrent access.
func (s *utxoCache) fetchEntries(outpoints []wire.OutPoint) ([]*UtxoEntry, error) {
	return s.fetchEntriesInterruptible(outpoints, nil)
}

// fetchEntriesInterruptible lets startup abandon a batch of disk reads
// without publishing a partial set of positive or negative cache entries.
func (s *utxoCache) fetchEntriesInterruptible(outpoints []wire.OutPoint,
	interrupt <-chan struct{}) ([]*UtxoEntry, error) {

	if interrupt != nil && interruptRequested(interrupt) {
		return nil, ErrInterruptRequested
	}
	entries := make([]*UtxoEntry, len(outpoints))
	var (
		missingOps    []wire.OutPoint
		missingOpsIdx []int
	)
	for i := range outpoints {
		if entry, ok := s.cachedEntries.get(outpoints[i]); ok {
			entries[i] = entry
			continue
		}

		// At this point, we have missing outpoints.  Allocate them now
		// so that we never allocate if the cache never misses.
		if len(missingOps) == 0 {
			missingOps = make([]wire.OutPoint, 0, len(outpoints))
			missingOpsIdx = make([]int, 0, len(outpoints))
		}

		missingOpsIdx = append(missingOpsIdx, i)
		missingOps = append(missingOps, outpoints[i])
	}

	// Return early and don't attempt access the database if we don't have any
	// missing outpoints.
	if len(missingOps) == 0 {
		if interrupt != nil && interruptRequested(interrupt) {
			return nil, ErrInterruptRequested
		}
		return entries, nil
	}

	// Fetch the missing outpoints in the cache from the database.
	dbEntries := make([]*UtxoEntry, len(missingOps))
	err := s.db.View(func(dbTx database.Tx) error {
		utxoBucket, err := dbUtxoBucket(dbTx)
		if err != nil {
			return err
		}

		for i := range missingOps {
			if interrupt != nil && interruptRequested(interrupt) {
				return ErrInterruptRequested
			}
			entry, err := dbFetchUtxoEntry(dbTx, utxoBucket, missingOps[i])
			if err != nil {
				return err
			}

			dbEntries[i] = entry
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	if interrupt != nil && interruptRequested(interrupt) {
		return nil, ErrInterruptRequested
	}

	// Add each of the entries to the UTXO cache and update their memory
	// usage.
	//
	// Cache misses as well as hits while there is space. Pure reads have
	// no corresponding flush at the end of a block.
	// Several readers can miss the same key before any finishes the DB read.
	// The chain's read lock excludes spend/flush operations, but not other fills.
	s.cachedEntries.mtx.Lock()
	used := uint64(s.cachedEntries.sizeLocked()) + s.totalEntryMemory
	for i, op := range missingOps {
		if used >= s.maxTotalMemoryUsage || dbEntries[i].memoryUsage() > s.maxTotalMemoryUsage-used {
			entries[missingOpsIdx[i]] = dbEntries[i]
			continue
		}
		resident, inserted := s.cachedEntries.storeLocked(op, dbEntries[i], s.totalEntryMemory, false)
		if inserted {
			s.totalEntryMemory += resident.memoryUsage()
			used += resident.memoryUsage()
		}
		entries[missingOpsIdx[i]] = resident
	}
	s.cachedEntries.mtx.Unlock()

	return entries, nil
}

// stageBlock prepares the changes for a previously validated block.
// Regular block validation already builds this view and the spend journal.
func (view *UtxoViewpoint) stageBlock(cache *utxoCache, block *btcutil.Block, stxos *[]SpentTxOut) error {
	if err := view.fetchInputUtxos(cache, block); err != nil {
		return err
	}
	return view.connectTransactions(block, stxos)
}

// replayBlock compares the inputs in the recovered UTXO view against the
// rollback data before publishing any changes or advancing the checkpoint.
func (s *utxoCache) replayBlock(block *btcutil.Block, journal []SpentTxOut,
	interrupt <-chan struct{}) error {

	view := NewUtxoViewpoint()
	// A single replay block may require thousands of disk lookups. Keep
	// read and shutdown errors separate from inconsistencies in the view.
	needed := view.findInputsToFetch(block)
	if err := view.fetchUtxosFromCache(s, needed, interrupt); err != nil {
		return err
	}
	spent := make([]SpentTxOut, 0, len(journal))
	if err := view.connectTransactions(block, &spent); err != nil {
		// During startup both the block and its inputs come from a
		// previously committed chain. A missing input here indicates a
		// gap in the restored data. Preserve any underlying I/O errors.
		if _, missing := err.(AssertError); missing {
			return database.Error{ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("cannot replay block %s at height %d",
					block.Hash(), block.Height()),
				Err: err}
		}
		return err
	}
	if !slices.EqualFunc(spent, journal, func(input, stored SpentTxOut) bool {
		// A zero height marks legacy records without origin metadata.
		return input.Amount == stored.Amount && bytes.Equal(input.PkScript, stored.PkScript) &&
			(stored.Height == 0 || (input.Height == stored.Height && input.IsCoinBase == stored.IsCoinBase))
	}) {
		return corruptBlockIndex("spend journal disagrees with UTXO replay at block %s (height %d)",
			block.Hash(), block.Height())
	}
	s.applyBlockView(block, view)
	return nil
}

// applyBlockView publishes a private, validated block view only after the
// database commit. Callers hold the chain write lock and relinquish the
// view here. No reads from the database are needed after commit.
func (s *utxoCache) applyBlockView(block *btcutil.Block, view *UtxoViewpoint) {
	overwrite, _, repeated := BIP30Overwrite(block)
	for op, entry := range view.entries {
		if entry == nil || !entry.isModified() {
			continue
		}
		s.applyEntry(op, entry, repeated && op == overwrite)
	}
}

// applyEntry replaces a single modified entry under the chain write lock.
func (s *utxoCache) applyEntry(op wire.OutPoint, entry *UtxoEntry, overwrite bool) {
	previous, _ := s.cachedEntries.get(op)
	s.totalEntryMemory -= previous.memoryUsage()
	if overwrite || (previous != nil && previous.IsSpent() && !previous.isFresh()) {
		// An unflushed deletion or a repeated coinbase may have an older
		// version on disk. A subsequent spend must still delete that key.
		entry.packedFlags &^= tfFresh
	}
	if entry.IsSpent() && entry.isFresh() {
		// Includes outputs created and spent within this block.
		s.cachedEntries.delete(op)
		return
	}
	if !entry.IsSpent() {
		// The script in the view may retain the whole block buffer.
		script := make([]byte, len(entry.pkScript))
		copy(script, entry.pkScript)
		entry.pkScript = script
	}
	s.cachedEntries.put(op, entry, s.totalEntryMemory)
	s.totalEntryMemory += entry.memoryUsage()
}

// writeCache stages the current cache and recovery point in dbTx. A
// later write or the database commit itself can still fail. The caller
// must invoke finishFlush only after the enclosing transaction commits.
func (s *utxoCache) writeCache(dbTx database.Tx, bestState *BestState) error {
	return s.writeCacheInterruptible(dbTx, bestState, nil)
}

func (s *utxoCache) writeCacheInterruptible(dbTx database.Tx, bestState *BestState, interrupt <-chan struct{}) error {
	if interruptRequested(interrupt) {
		return ErrInterruptRequested
	}
	// Dirty rows are relative to the last durable checkpoint. Verify
	// that base in the same writer that applies them, including retries
	// and flushes embedded in a block connect or disconnect.
	if s.lastFlushHash != (chainhash.Hash{}) {
		base, err := readUtxoCheckpoint(dbTx)
		if err != nil {
			return err
		}
		if base == nil || *base != s.lastFlushHash {
			return fmt.Errorf("UTXO recovery point changed since last flush at %s", s.lastFlushHash)
		}
	}
	if sharedutxo.Active(dbTx) && s.lastFlushHash != bestState.Hash {
		return AssertError("shared cache cannot advance the checkpoint")
	}
	utxoBucket, err := dbUtxoBucket(dbTx)
	if err != nil {
		return err
	}
	for i := range s.cachedEntries.maps {
		for outpoint, entry := range s.cachedEntries.maps[i] {
			if interrupt != nil && interruptRequested(interrupt) {
				return ErrInterruptRequested
			}
			switch {
			// A cached miss has no corresponding row to delete.
			case entry == nil || !entry.isModified():
				continue
			case sharedutxo.Active(dbTx):
				return AssertError("dirty native cache in shared mode")
			case entry.IsSpent():
				err := dbDeleteUtxoEntry(utxoBucket, outpoint)
				if err != nil {
					return err
				}
			default:
				// Persist a new or updated output.
				err := dbPutUtxoEntry(utxoBucket, outpoint, entry)
				if err != nil {
					return err
				}
			}
		}
	}
	return putRecoveryPoint(dbTx, &bestState.Hash, interrupt)
}

// A shutdown while staging the marker can still roll back the enclosing
// transaction. Once committed, the cache must acknowledge that checkpoint.
func putRecoveryPoint(tx database.Tx, hash *chainhash.Hash, interrupt <-chan struct{}) error {
	if interruptRequested(interrupt) {
		return ErrInterruptRequested
	}
	if err := dbPutUtxoStateConsistency(tx, hash); err != nil {
		return err
	}
	if interruptRequested(interrupt) {
		return ErrInterruptRequested
	}
	return nil
}

func (s *utxoCache) clearEntries() {
	s.cachedEntries.deleteMaps()
	s.totalEntryMemory = 0
}

func (s *utxoCache) finishFlush(bestState *BestState) {
	s.clearEntries()
	s.lastFlushHash = bestState.Hash
	s.lastFlushTime = time.Now()
}

// flush flushes the UTXO state to the database if a flush is needed with the given flush mode.
//
// This function MUST be called with the chain state lock held (for writes).
func (s *utxoCache) flush(mode FlushMode, bestState *BestState) error {
	return s.flushInterruptible(mode, bestState, nil)
}

// Only startup replay supplies an interrupt. The running node's required
// shutdown flush must still finish after its stop signal has been sent.
func (s *utxoCache) flushInterruptible(mode FlushMode, bestState *BestState, interrupt <-chan struct{}) error {
	if interruptRequested(interrupt) {
		return ErrInterruptRequested
	}
	var threshold uint64
	switch mode {
	case FlushRequired:
		threshold = 0

	case FlushIfNeeded:
		// If we performed a flush in the current best state, we have nothing to do.
		if bestState.Hash == s.lastFlushHash {
			return nil
		}

		threshold = s.maxTotalMemoryUsage

	case FlushPeriodic:
		// If the time since the last flush is over the periodic interval,
		// force a flush.  Otherwise just flush when the cache is full.
		if time.Since(s.lastFlushTime) > utxoFlushPeriodicInterval {
			threshold = 0
		} else {
			threshold = s.maxTotalMemoryUsage
		}
	}

	if size := s.totalMemoryUsage(); size >= threshold {
		totalMiB := cacheMiB(size)
		log.Infof("Flushing UTXO cache of %d MiB with %d entries to disk. For large sizes, "+
			"this can take up to several minutes...", totalMiB, s.cachedEntries.length())

		if err := s.db.Update(func(tx database.Tx) error {
			return s.writeCacheInterruptible(tx, bestState, interrupt)
		}); err != nil {
			return err
		}
		s.finishFlush(bestState)
	}

	return nil
}

// FlushUtxoCache flushes the UTXO state to the database if a flush is needed with the
// given flush mode.
//
// This function is safe for concurrent access.
func (b *BlockChain) FlushUtxoCache(mode FlushMode) error {
	b.chainLock.Lock()
	defer b.chainLock.Unlock()

	return b.utxoCache.flush(mode, b.BestSnapshot())
}

// checkUtxoTip verifies only the outpoints touched by the checkpoint
// block. A restored tip marker can be newer than the accompanying table.
// Applying spends in order also covers outputs spent in the same block.
func checkUtxoTip(tx database.Tx, tip *blockNode, interrupt <-chan struct{}) error {
	bucket, err := dbUtxoBucket(tx)
	if err != nil {
		return err
	}
	if tip.height == 0 {
		if sharedutxo.Active(tx) {
			return checkSharedGenesis(tx)
		}
		// The genesis coinbase is never entered in the UTXO set.
		if bucket.Cursor().First() {
			return corruptBlockIndex("nonempty UTXO table at genesis checkpoint %s", tip.hash)
		}
		return nil
	}
	block, err := dbFetchBlockByNode(tx, tip)
	if err != nil {
		return err
	}
	return checkCheckpointCoins(block, interrupt, func(op wire.OutPoint) (*UtxoEntry, error) {
		return dbFetchUtxoEntry(tx, bucket, op)
	})
}

// checkDetachPoint checks the same coins startup would read if the node
// stopped at this parent. Overlay the prospective disconnects on the live
// cache and use a read-only snapshot for misses. Do not retain provisional
// reads in the cache if this check fails.
func (b *BlockChain) checkDetachPoint(block *btcutil.Block, view *UtxoViewpoint) error {
	if block.Height() == 0 {
		// Genesis has no spendable outputs.
		return nil
	}
	return b.db.View(func(tx database.Tx) error {
		bucket, err := dbUtxoBucket(tx)
		if err != nil {
			return err
		}
		return checkCheckpointCoins(block, nil, func(op wire.OutPoint) (*UtxoEntry, error) {
			if entry, ok := view.entries[op]; ok {
				return entry, nil
			}
			if entry, ok := b.utxoCache.cachedEntries.get(op); ok {
				return entry, nil
			}
			return dbFetchUtxoEntry(tx, bucket, op)
		})
	})
}

// checkCheckpointCoins derives the final state of the outputs touched by
// one non-genesis block. Spent cache entries and absent rows are equivalent.
func checkCheckpointCoins(block *btcutil.Block, interrupt <-chan struct{},
	lookup func(wire.OutPoint) (*UtxoEntry, error)) error {

	view := NewUtxoViewpoint()
	for i, transaction := range block.Transactions() {
		if interruptRequested(interrupt) {
			return ErrInterruptRequested
		}
		if i > 0 {
			for _, in := range transaction.MsgTx().TxIn {
				view.entries[in.PreviousOutPoint] = nil
			}
		}
		// Include unspendable outputs in the absence checks, then let
		// the normal view logic populate all spendable outputs.
		for n := range transaction.MsgTx().TxOut {
			view.entries[wire.OutPoint{Hash: *transaction.Hash(), Index: uint32(n)}] = nil
		}
		view.AddTxOuts(transaction, block.Height())
	}
	for op, want := range view.entries {
		if interruptRequested(interrupt) {
			return ErrInterruptRequested
		}
		got, err := lookup(op)
		if err != nil {
			return err
		}
		if interruptRequested(interrupt) {
			return ErrInterruptRequested
		}
		if got != nil && got.IsSpent() {
			got = nil
		}
		if got == nil && want == nil {
			continue
		}
		if got == nil || want == nil || got.Amount() != want.Amount() ||
			got.BlockHeight() != want.BlockHeight() || got.IsCoinBase() != want.IsCoinBase() ||
			!bytes.Equal(got.PkScript(), want.PkScript()) {
			return corruptBlockIndex("UTXO %s disagrees with checkpoint block %s at height %d", op, block.Hash(), block.Height())
		}
	}
	return nil
}

// InitConsistentState checks the consistency status of the utxo state and
// replays blocks if it lags behind the best state of the blockchain.
//
// It needs to be ensured that the chainView passed to this method does not
// get changed during the execution of this method.
func (b *BlockChain) InitConsistentState(tip *blockNode, interrupt <-chan struct{}) (result error) {
	s := b.utxoCache

	if interruptRequested(interrupt) {
		return ErrInterruptRequested
	}

	// Check the target before even the clean and legacy startup paths
	// can publish a checkpoint or advance the in-memory prune horizon.
	if tip == nil || (b.bestChain != nil && b.bestChain.Tip() != tip) {
		return AssertError("UTXO recovery tip does not match the active chain")
	}

	// Load the consistency status from the database.
	var statusHash *chainhash.Hash
	if err := s.db.View(func(dbTx database.Tx) error {
		var err error
		statusHash, err = readUtxoCheckpoint(dbTx)
		if err != nil {
			return err
		}
		if statusHash != nil && *statusHash == tip.hash {
			if sharedutxo.Active(dbTx) {
				if err := checkSharedRecovery(dbTx, tip, interrupt); err != nil {
					return err
				}
			}
			return checkUtxoTip(dbTx, tip, interrupt)
		}
		if sharedutxo.Active(dbTx) {
			return fmt.Errorf("shared UTXO checkpoint is missing or stale")
		}
		return nil
	}); err != nil {
		return fmt.Errorf("read UTXO recovery point: %w", err)
	}
	if interruptRequested(interrupt) {
		return ErrInterruptRequested
	}

	// Older databases predate caching. A missing marker can also be the
	// result of a partial restore. Verify the tip in the writer before
	// labeling this UTXO table as current.
	if statusHash == nil {
		err := s.db.Update(func(dbTx database.Tx) error {
			if interruptRequested(interrupt) {
				return ErrInterruptRequested
			}
			if dbFetchUtxoStateConsistency(dbTx) != nil {
				return fmt.Errorf("UTXO recovery point changed during startup")
			}
			if err := checkUtxoTip(dbTx, tip, interrupt); err != nil {
				return err
			}
			return putRecoveryPoint(dbTx, &tip.hash, interrupt)
		})
		if err != nil {
			return err
		}

		s.lastFlushHash = tip.hash
		s.lastFlushTime = time.Now()
		return nil
	}

	// If state is consistent, we are done.
	if statusHash.IsEqual(&tip.hash) {
		log.Debugf("UTXO state consistent at (%d:%v)", tip.height, tip.hash)

		// The last flush hash is set to the default value of all 0s. Set
		// it to the tip since we checked it's consistent.
		s.lastFlushHash = tip.hash

		// Set the last flush time as now since we know the state is consistent
		// at this time.
		s.lastFlushTime = time.Now()

		return nil
	}

	lastFlushNode := b.index.LookupNode(statusHash)
	if lastFlushNode == nil {
		return corruptBlockIndex("unknown UTXO recovery point %s", statusHash)
	}
	log.Infof("Reconstructing UTXO state after an unclean shutdown. The UTXO state is "+
		"consistent at block %s (%d) but the chainstate is at block %s (%d),  This may "+
		"take a long time...", statusHash.String(), lastFlushNode.height,
		tip.hash.String(), tip.height)

	if !b.bestChain.Contains(lastFlushNode) {
		return corruptBlockIndex("UTXO recovery point %s is not in the active chain", statusHash)
	}

	// A marker can name a valid ancestor while the table belongs to
	// another height. Check the starting block before skipping over it.
	// Pruning flushes before removing a checkpoint block.
	err := s.db.View(func(tx database.Tx) error {
		if err := checkBestMappings(tx, lastFlushNode.hash, lastFlushNode.height); err != nil {
			return err
		}
		return checkUtxoTip(tx, lastFlushNode, interrupt)
	})
	if err != nil {
		return fmt.Errorf("verify UTXO recovery point: %w", err)
	}

	if interruptRequested(interrupt) {
		return ErrInterruptRequested
	}

	// Pruning must retain the blocks needed to replay from the persisted
	// checkpoint. Only a successful flush during or after replay can move
	// this horizon forward, even if the entire replay fits in memory.
	s.lastFlushHash = *statusHash
	s.lastFlushTime = time.Now()

	// Only startup replay can discard an uncommitted batch. Keep the
	// last successful flush and forget both staged writes and cached
	// misses, so a retry starts at the durable recovery point.
	defer func() {
		if result != nil {
			s.clearEntries()
		}
	}()
	// Walk the height-indexed chain without allocating a list of the gap.
	for node := lastFlushNode; node != tip; {
		if interruptRequested(interrupt) {
			return ErrInterruptRequested
		}
		node = b.bestChain.Next(node)
		if node == nil {
			return AssertError("missing active chain block during UTXO recovery")
		}

		block, journal, err := fetchBlockWithJournal(s.db, node)
		if err != nil {
			return err
		}
		if interruptRequested(interrupt) {
			return ErrInterruptRequested
		}

		err = s.replayBlock(block, journal, interrupt)
		if err != nil {
			return err
		}

		// Flush the utxo cache if needed.  This will in turn update the
		// consistent state to this block.
		err = s.flushInterruptible(FlushIfNeeded, &BestState{Hash: node.hash, Height: node.height}, interrupt)
		if err != nil {
			return err
		}

		if interruptRequested(interrupt) {
			log.Warn("UTXO state reconstruction interrupted")

			return ErrInterruptRequested
		}
	}
	log.Debug("UTXO state reconstruction done")

	// A small replay can fit entirely in memory. An OBTC index rebuilding
	// from disk must see these entries and the correct flush marker together.
	// Clean startup returns above without an extra flush.
	if b.indexManager != nil && chaincfg.IsOBTC(b.chainParams) {
		b.chainLock.Lock()
		defer b.chainLock.Unlock()
		return s.flushInterruptible(FlushRequired, b.BestSnapshot(), interrupt)
	}

	return nil
}

// pruneEffects computes the checkpoint requirement and the new lower
// bound for contiguous active-chain data. Only publish the height after
// commit. A tall side branch must not raise the active prune height.
func (b *BlockChain) pruneEffects(deleted []chainhash.Hash) (flush bool, first int32) {
	last := b.index.LookupNode(&b.utxoCache.lastFlushHash)
	flush = last == nil
	first = b.pruneHeight
	for i := range deleted {
		node := b.index.LookupNode(&deleted[i])
		if node == nil {
			continue
		}
		if !flush && node.height >= last.height {
			flush = true
		}
		if node.height >= first && b.bestChain.Contains(node) {
			first = node.height + 1
		}
	}
	return flush, first
}
