// Copyright (c) 2013-2017 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package netsync

import (
	"container/list"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/errutil"
	"github.com/btcsuite/btcd/mempool"
	peerpkg "github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
)

const (
	// MaxPeerCount keeps peer counts representable in RPC reports
	// and the sync queue length representable on 32-bit platforms.
	MaxPeerCount    = min(math.MaxInt32, math.MaxInt/messagesPerPeer)
	messagesPerPeer = 3

	// minInFlightBlocks is the minimum number of blocks that should be
	// in the request queue for headers-first mode before requesting
	// more.
	minInFlightBlocks = 10

	// maxRejectedTxns is the maximum number of rejected transactions
	// hashes to store in memory.
	maxRejectedTxns = 1000

	// maxRequestedBlocks is the maximum number of requested block
	// hashes to store in memory.
	maxRequestedBlocks = wire.MaxInvPerMsg

	// maxRequestedTxns is the maximum number of requested transactions
	// hashes to store in memory.
	maxRequestedTxns = wire.MaxInvPerMsg

	// maxStallDuration is the time after which we will disconnect our
	// current sync peer if we haven't made progress.
	maxStallDuration = 3 * time.Minute

	// stallSampleInterval the interval at which we will check to see if our
	// sync has stalled.
	stallSampleInterval = 30 * time.Second
)

// zeroHash is the zero value hash (all zeros).  It is defined as a convenience.
var zeroHash chainhash.Hash

// newPeerMsg signifies a newly connected peer to the block handler.
type newPeerMsg struct {
	peer *peerpkg.Peer
}

// blockMsg packages a bitcoin block message and the peer it came from together
// so the block handler has access to that information.
type blockMsg struct {
	block *btcutil.Block
	peer  *peerpkg.Peer
	reply chan struct{}
}

// invMsg packages a bitcoin inv message and the peer it came from together
// so the block handler has access to that information.
type invMsg struct {
	inv  *wire.MsgInv
	peer *peerpkg.Peer
}

// headersMsg packages a bitcoin headers message and the peer it came from
// together so the block handler has access to that information.
type headersMsg struct {
	headers *wire.MsgHeaders
	peer    *peerpkg.Peer
}

// notFoundMsg packages a bitcoin notfound message and the peer it came from
// together so the block handler has access to that information.
type notFoundMsg struct {
	notFound *wire.MsgNotFound
	peer     *peerpkg.Peer
}

// donePeerMsg signifies a newly disconnected peer to the block handler.
type donePeerMsg struct {
	peer *peerpkg.Peer
}

// txMsg packages a bitcoin tx message and the peer it came from together
// so the block handler has access to that information.
type txMsg struct {
	tx    *btcutil.Tx
	peer  *peerpkg.Peer
	reply chan struct{}
}

// getSyncPeerMsg is a message type to be sent across the message channel for
// retrieving the current sync peer.
type getSyncPeerMsg struct {
	reply chan int32
}

// processBlockResponse is a response sent to the reply channel of a
// processBlockMsg.
type processBlockResponse struct {
	isOrphan bool
	err      error
}

// processBlockMsg is a message type to be sent across the message channel
// for requested a block is processed.  Note this call differs from blockMsg
// above in that blockMsg is intended for blocks that came from peers and have
// extra handling whereas this message essentially is just a concurrent safe
// way to call ProcessBlock on the internal block chain instance.
type processBlockMsg struct {
	block *btcutil.Block
	flags blockchain.BehaviorFlags
	reply chan processBlockResponse
}

// isCurrentMsg is a message type to be sent across the message channel for
// requesting whether or not the sync manager believes it is synced with the
// currently connected peers.
type isCurrentMsg struct {
	reply chan bool
}

// pauseMsg is a message type to be sent across the message channel for
// pausing the sync manager.  This effectively provides the caller with
// exclusive access over the manager until a receive is performed on the
// unpause channel.
type pauseMsg struct {
	paused  chan struct{}
	unpause <-chan struct{}
}

// syncPhase distinguishes an unverified header batch from the blocks
// requested after the entire batch has linked to a checkpoint.
type syncPhase uint8

const (
	syncByInv syncPhase = iota
	syncHeaders
	syncHeaderBlocks
)

// headerNode is used as a node in a list of headers that are linked together
// between checkpoints.
type headerNode struct {
	height int32
	hash   *chainhash.Hash
}

// peerSyncState stores additional information that the SyncManager tracks
// about a peer.
type peerSyncState struct {
	id              int32
	requestQueue    []*wire.InvVect
	requestedTxns   map[chainhash.Hash]struct{}
	requestedBlocks map[chainhash.Hash]struct{}
}

func newPeerSyncState() *peerSyncState {
	return &peerSyncState{
		requestedTxns:   make(map[chainhash.Hash]struct{}),
		requestedBlocks: make(map[chainhash.Hash]struct{}),
	}
}

// limitAdd inserts a value into a bounded map and reports any eviction.
// Refreshing an existing entry does not need additional space.
func limitAdd[V any](m map[chainhash.Hash]V, hash chainhash.Hash,
	value V, limit int) (chainhash.Hash, bool) {

	if limit <= 0 {
		return chainhash.Hash{}, false
	}
	var evicted chainhash.Hash
	var dropped bool
	if len(m) >= limit {
		if _, exists := m[hash]; !exists {
			for key := range m {
				evicted, dropped = key, true
				delete(m, key)
				break
			}
		}
	}
	m[hash] = value
	return evicted, dropped
}

// Keep one alternate announcement per pending request. Only the ID
// is needed, so a disconnected alternate cannot keep peer state alive.
type pendingRequest struct {
	owner     *peerSyncState
	alternate int32
}

// A previous peer may still send a reply after a stall or eviction.
// Its local entry remains valid until the response is accounted for.
type requestOwners map[chainhash.Hash]pendingRequest

func (o requestOwners) pending(state *peerSyncState, hash chainhash.Hash) bool {
	req, ok := o[hash]
	if ok && req.owner != state {
		req.alternate = state.id
		o[hash] = req
	}
	return ok
}

// release returns the alternate source only when releasing the owner.
// A notfound from the alternate itself withdraws its earlier offer.
func (o requestOwners) release(state *peerSyncState, hash chainhash.Hash) int32 {
	req, ok := o[hash]
	if !ok {
		return 0
	}
	if req.owner == state {
		delete(o, hash)
		return req.alternate
	}
	if req.alternate == state.id {
		req.alternate = 0
		o[hash] = req
	}
	return 0
}

func (o requestOwners) add(state *peerSyncState, local map[chainhash.Hash]struct{},
	hash chainhash.Hash, limit int) {

	// Evict locally first so the two maps need not lose different
	// entries when both reach their limit on the same request.
	if evicted, ok := limitAdd(local, hash, struct{}{}, limit); ok {
		o.release(state, evicted)
	}
	limitAdd(o, hash, pendingRequest{owner: state}, limit)
}

// SyncManager is used to communicate block related messages with peers. The
// SyncManager is started as by executing Start() in a goroutine. Once started,
// it selects peers to sync from and starts the initial block download. Once the
// chain is in sync, the SyncManager handles incoming block and header
// notifications and relays announcements of new blocks to peers.
type SyncManager struct {
	peerNotifier     PeerNotifier
	started          int32
	shutdown         int32
	chain            *blockchain.BlockChain
	subscription     *blockchain.NotificationSubscription
	txMemPool        *mempool.TxPool
	chainParams      *chaincfg.Params
	progressLogger   *blockProgressLogger
	msgChan          chan interface{}
	sendMu           sync.RWMutex // serializes queue closure with sends and Start
	stopOnce         sync.Once
	stopErr          error // written by the block handler before wg.Done
	storageFailed    chan struct{}
	reacceptFailed   chan struct{} // closed on the first fatal disconnected input read
	reacceptOnce     sync.Once
	reacceptErr      error // published by closing reacceptFailed
	beforeFinalFlush func()
	wg               sync.WaitGroup
	quit             chan struct{}

	// The block handler selects the peer. Chain notifications may
	// concurrently consult the selected peer to check sync progress.
	syncPeer atomic.Pointer[peerpkg.Peer]

	// These fields should only be accessed from the blockHandler thread
	rejectedTxns     map[chainhash.Hash]struct{}
	rejectedTip      *blockchain.BestState
	requestedTxns    requestOwners
	requestedBlocks  requestOwners
	orphanSources    map[chainhash.Hash]orphanSource
	deferred         map[int32]*deferredBatch
	deferredCount    int
	peerStates       map[*peerpkg.Peer]*peerSyncState
	lastProgressTime time.Time

	// The following fields are used for headers-first mode.
	disableCheckpoints bool
	phase              syncPhase
	headerList         *list.List
	startHeader        *list.Element
	retryHeaderLookup  bool // a local read stopped the current download plan
	nextCheckpoint     *chaincfg.Checkpoint

	// An optional fee estimator.
	feeEstimator *mempool.FeeEstimator
}

// resetHeaderState discards the previous peer's download plan.
func (sm *SyncManager) resetHeaderState() {
	sm.phase = syncByInv
	sm.headerList.Init()
	sm.startHeader = nil
	sm.retryHeaderLookup = false
	sm.nextCheckpoint = nil
}

// requestBlocks uses the same error handling for initial requests,
// continuation and recovery. A failed request is not recorded by the peer.
func requestBlocks(peer *peerpkg.Peer, locator blockchain.BlockLocator, stop *chainhash.Hash) {
	if err := peer.PushGetBlocksMsg(locator, stop); err != nil {
		log.Warnf("Failed to request blocks from %s: %v", peer, err)
	}
}

// requestOrphanParents searches from the latest local tip to the earliest
// known orphan, whether its body or another announcement triggered the search.
func (sm *SyncManager) requestOrphanParents(peer *peerpkg.Peer, hash *chainhash.Hash) {
	// Another source may announce the child after we downloaded it.
	// Preserve that offer if the original provider goes away.
	if src, ok := sm.orphanSources[*hash]; ok && src.peer != peer.ID() && peer.IsWitnessEnabled() {
		src.alternate = peer.ID()
		sm.orphanSources[*hash] = src
	}
	root := sm.chain.GetOrphanRoot(hash)
	locator, err := sm.chain.LatestBlockLocator()
	if err != nil {
		log.Warnf("Failed to locate the latest block: %v", err)
		return
	}
	requestBlocks(peer, locator, root)
}

// requestFromTip starts a round of synchronization. The locator, first
// header and next checkpoint must all refer to the same tip, which can
// change while waiting for a peer or between rounds.
func (sm *SyncManager) requestFromTip(peer *peerpkg.Peer, best *blockchain.BestState) {
	sm.resetHeaderState()
	locator := sm.chain.BlockLocatorFromHash(&best.Hash)
	checkpoint := sm.findNextHeaderCheckpoint(best.Height)

	// A shorter peer can provide blocks but cannot complete the header
	// chain to the checkpoint. Use ordinary block validation in that case.
	if checkpoint == nil || peer.LastBlock() < checkpoint.Height ||
		sm.chainParams == &chaincfg.RegressionNetParams {

		requestBlocks(peer, locator, &zeroHash)
		return
	}

	if err := peer.PushGetHeadersMsg(locator, checkpoint.Hash); err != nil {
		log.Warnf("Failed to request headers from %s: %v", peer, err)
		return
	}
	sm.nextCheckpoint = checkpoint
	sm.phase = syncHeaders
	sm.headerList.PushBack(&headerNode{height: best.Height, hash: &best.Hash})
	log.Infof("Downloading headers for blocks %d to %d from peer %s",
		best.Height+1, checkpoint.Height, peer.Addr())
}

// findNextHeaderCheckpoint returns the next checkpoint after the passed height.
// It returns nil when there is not one either because the height is already
// later than the final checkpoint or some other reason such as disabled
// checkpoints.
func (sm *SyncManager) findNextHeaderCheckpoint(height int32) *chaincfg.Checkpoint {
	if sm.disableCheckpoints {
		return nil
	}
	checkpoints := sm.chain.Checkpoints()
	if len(checkpoints) == 0 {
		return nil
	}

	// There is no next checkpoint if the height is already after the final
	// checkpoint.
	finalCheckpoint := &checkpoints[len(checkpoints)-1]
	if height >= finalCheckpoint.Height {
		return nil
	}

	// Find the next checkpoint.
	nextCheckpoint := finalCheckpoint
	for i := len(checkpoints) - 2; i >= 0; i-- {
		if height >= checkpoints[i].Height {
			break
		}
		nextCheckpoint = &checkpoints[i]
	}
	return nextCheckpoint
}

// startSync chooses an eligible peer without interrupting an active
// download. Once caught up, a higher peer can take over immediately,
// even if the previous source remains connected.
func (sm *SyncManager) startSync() {
	active := sm.syncPeer.Load()
	best := sm.chain.BestSnapshot()
	if active != nil && (sm.phase != syncByInv || active.LastBlock() > best.Height) {
		return
	}

	// Once the segwit soft-fork package has activated, we only
	// want to sync from peers which are witness enabled to ensure
	// that we fully validate all blockchain data.
	segwitActive, err := sm.chain.IsDeploymentActive(chaincfg.DeploymentSegwit)
	if err != nil {
		log.Errorf("Unable to query for segwit soft-fork state: %v", err)
		return
	}

	var higherPeers, equalPeers []*peerpkg.Peer
	for peer := range sm.peerStates {
		if !peer.Connected() {
			log.Debugf("peer %v is disconnected, skipping", peer)
			continue
		}

		if segwitActive && !peer.IsWitnessEnabled() {
			log.Debugf("peer %v not witness enabled, skipping", peer)
			continue
		}

		// A peer can catch up or move outside its advertised service
		// range while another peer is syncing. Compare a single height
		// snapshot with our current tip, including equal-height backups.
		gap := int64(peer.LastBlock()) - int64(best.Height)
		if gap < 0 || !sm.canServeSyncRange(peer, gap) {
			continue
		}
		if gap == 0 {
			equalPeers = append(equalPeers, peer)
			continue
		}

		// This peer has a height greater than our own, we'll consider
		// it in the set of better peers from which we'll randomly
		// select.
		higherPeers = append(higherPeers, peer)
	}

	if active != nil && len(higherPeers) == 0 {
		return
	}
	if sm.chain.IsCurrent() && len(higherPeers) == 0 {
		log.Infof("Caught up to block %s(%d)", best.Hash.String(), best.Height)
		return
	}

	// Pick randomly from the set of peers greater than our block height,
	// falling back to a random peer of the same height if none are greater.
	//
	// TODO(conner): Use a better algorithm to ranking peers based on
	// observed metrics and/or sync in parallel.
	var bestPeer *peerpkg.Peer
	switch {
	case len(higherPeers) > 0:
		bestPeer = higherPeers[rand.Intn(len(higherPeers))]

	case len(equalPeers) > 0:
		bestPeer = equalPeers[rand.Intn(len(equalPeers))]
	}

	// Start syncing from the best peer if one was selected.
	if bestPeer != nil {
		log.Infof("Syncing to block height %d from peer %v",
			bestPeer.LastBlock(), bestPeer.Addr())
		// A previous attempt with this peer may have started from
		// exactly the same tip. Suppress duplicates only within a round.
		bestPeer.ResetSyncRequestHistory()
		sm.requestFromTip(bestPeer, best)
		sm.syncPeer.Store(bestPeer)

		// Reset the last progress time now that we have a non-nil
		// syncPeer to avoid instantly detecting it as stalled in the
		// event the progress time hasn't been updated recently.
		sm.lastProgressTime = time.Now()
	} else {
		log.Warnf("No sync peer candidates available")
	}
}

// canServeSyncRange checks whether a peer offers the blocks between
// the local tip (exclusive) and its advertised height (inclusive).
func (sm *SyncManager) canServeSyncRange(peer *peerpkg.Peer, blocksNeeded int64) bool {
	// Typically a peer is not a candidate for sync if it's not a full node,
	// however regression test is special in that the regression tool is
	// not a full node and still needs to be considered a sync candidate.
	if sm.chainParams == &chaincfg.RegressionNetParams {
		// The peer is not a candidate if it's not coming from localhost
		// or the hostname can't be determined for some reason.
		host, _, err := net.SplitHostPort(peer.Addr())
		if err != nil {
			return false
		}

		if host != "127.0.0.1" && host != "localhost" {
			return false
		}

		// Candidate if all checks passed.
		return true
	}

	services := peer.Services()
	return services.HasFlag(wire.SFNodeNetwork) ||
		(services.HasFlag(wire.SFNodeNetworkLimited) &&
			blocksNeeded <= wire.NodeNetworkLimitedBlockThreshold)
}

// handleNewPeerMsg deals with new peers that have signalled they may
// be considered as a sync peer (they have already successfully negotiated).  It
// also starts syncing if needed.  It is invoked from the syncHandler goroutine.
func (sm *SyncManager) handleNewPeerMsg(peer *peerpkg.Peer) {
	// Ignore if in the process of shutting down.
	if atomic.LoadInt32(&sm.shutdown) != 0 {
		return
	}

	if _, exists := sm.peerStates[peer]; exists {
		return
	}
	log.Infof("New valid peer %s (%s)", peer, peer.UserAgent())
	state := newPeerSyncState()
	state.id = peer.ID()
	sm.peerStates[peer] = state
	sm.startSync()
}

// handleStallSample will switch to a new sync peer if the current one has
// stalled. This is detected when by comparing the last progress timestamp with
// the current time, and disconnecting the peer if we stalled before reaching
// their highest advertised block.
func (sm *SyncManager) handleStallSample() {
	if atomic.LoadInt32(&sm.shutdown) != 0 {
		return
	}

	// Local submissions can promote orphans outside this handler.
	if sm.checkOrphanFailures() {
		return
	}

	// A temporary read error may have interrupted the only announcement
	// of a block or transaction. Retry even when we are caught up and
	// have no selected sync peer. New errors wait for the next tick.
	if sm.phase == syncByInv && sm.deferredCount != 0 {
		sm.retryDeferred()
		if sm.stopErr != nil {
			return
		}
	}

	// A connected peer can become usable without a new connection.
	syncPeer := sm.syncPeer.Load()
	if syncPeer == nil {
		if len(sm.peerStates) > 0 && !sm.chain.IsCurrent() {
			sm.startSync()
		}
		return
	}

	// A paused download due to a local index read is not a peer
	// stall. Retry once per sample even when no replies remain.
	if sm.retryHeaderLookup {
		sm.advanceHeaderBlocks()
		return
	}

	// If the stall timeout has not elapsed, exit early.
	if time.Since(sm.lastProgressTime) <= maxStallDuration {
		return
	}

	// Check to see that the peer's sync state exists.
	state, exists := sm.peerStates[syncPeer]
	if !exists {
		return
	}

	retries := sm.clearRequestedState(state)

	disconnectSyncPeer := sm.shouldDCStalledSyncPeer()
	sm.updateSyncPeer(disconnectSyncPeer)
	sm.retryInventory(retries)
}

// shouldDCStalledSyncPeer determines whether or not we should disconnect a
// stalled sync peer. If the peer has stalled and its reported height is greater
// than our own best height, we will disconnect it. Otherwise, we will keep the
// peer connected in case we are already at tip.
func (sm *SyncManager) shouldDCStalledSyncPeer() bool {
	syncPeer := sm.syncPeer.Load()
	lastBlock := syncPeer.LastBlock()
	startHeight := syncPeer.StartingHeight()

	var peerHeight int32
	if lastBlock > startHeight {
		peerHeight = lastBlock
	} else {
		peerHeight = startHeight
	}

	// If we've stalled out yet the sync peer reports having more blocks for
	// us we will disconnect them. This allows us at tip to not disconnect
	// peers when we are equal or they temporarily lag behind us.
	best := sm.chain.BestSnapshot()
	return peerHeight > best.Height
}

// handleDonePeerMsg deals with peers that have signalled they are done.  It
// removes the peer as a candidate for syncing and in the case where it was
// the current sync peer, attempts to select a new best peer to sync from.  It
// is invoked from the syncHandler goroutine.
func (sm *SyncManager) handleDonePeerMsg(peer *peerpkg.Peer) {
	state, exists := sm.peerStates[peer]
	if !exists {
		log.Warnf("Received done peer message for unknown peer %s", peer)
		return
	}

	// Remove the peer from the list of candidate peers.
	delete(sm.peerStates, peer)
	if batch := sm.deferred[state.id]; batch != nil {
		sm.deferredCount -= len(batch.order)
		delete(sm.deferred, state.id)
	}

	log.Infof("Lost peer %s", peer)

	// A disconnect can arrive while a queued tx is still being
	// processed. Evict on this handler after all earlier submissions.
	sm.removePeerOrphans(state)

	retries := sm.clearRequestedState(state)

	if peer == sm.syncPeer.Load() {
		// Update the sync peer. The server has already disconnected the
		// peer before signaling to the sync manager.
		sm.updateSyncPeer(false)
	}
	sm.retryInventory(retries)
}

func (sm *SyncManager) removePeerOrphans(state *peerSyncState) {
	if sm.txMemPool == nil || state.id == 0 {
		return
	}
	if n := sm.txMemPool.RemoveOrphansByTag(mempool.Tag(state.id)); n > 0 {
		log.Debugf("Evicted %d orphan transactions for peer %d", n, state.id)
	}
}

// Group retries by source so a disconnect or a batch of notfound
// messages requires just one pass over the connected peers.
type requestRetries map[int32][]wire.InvVect

func (r requestRetries) add(id int32, kind wire.InvType, hash chainhash.Hash) {
	if id != 0 {
		r[id] = append(r[id], wire.InvVect{Type: kind, Hash: hash})
	}
}

// Preserve block order within each source while coalescing repeated
// announcements. A notfound withdraws an item until reannounced.
type deferredBatch struct {
	order  []wire.InvVect
	wanted map[wire.InvVect]bool
}

// Keep at most one inventory message worth of local retries across all
// peers. Only retain identifiers, never the incoming message or a peer.
func (sm *SyncManager) deferInventory(id int32, kind wire.InvType, hash chainhash.Hash) {
	if id == 0 {
		return
	}
	iv := wire.InvVect{Type: kind, Hash: hash}
	batch := sm.deferred[id]
	if batch != nil {
		if _, exists := batch.wanted[iv]; exists {
			batch.wanted[iv] = true
			return
		}
	}
	if sm.deferredCount >= wire.MaxInvPerMsg {
		return
	}
	if sm.deferred == nil {
		sm.deferred = make(map[int32]*deferredBatch)
	}
	if batch == nil {
		batch = &deferredBatch{wanted: make(map[wire.InvVect]bool)}
		sm.deferred[id] = batch
	}
	batch.order = append(batch.order, iv)
	batch.wanted[iv] = true
	sm.deferredCount++
}

// A source that was current at announcement time may be temporarily
// ineligible while a higher peer catches us up. Keep its batch until
// we can use it again or the peer leaves.
func (sm *SyncManager) retryDeferred() {
	active, current := sm.syncPeer.Load(), sm.current()
	// A backup can leave before the owner's write fails. Start with
	// an empty queue so stale IDs cannot occupy slots indefinitely.
	batches := sm.deferred
	sm.deferred = make(map[int32]*deferredBatch)
	sm.deferredCount = 0
	for peer, state := range sm.peerStates {
		batch := batches[state.id]
		if batch == nil || !peer.Connected() {
			continue
		}
		if peer != active && !current {
			sm.deferred[state.id] = batch
			sm.deferredCount += len(batch.order)
			continue
		}
		pending := batch.order[:0]
		for _, iv := range batch.order {
			if batch.wanted[iv] {
				pending = append(pending, iv)
			}
		}
		sm.retryFromPeer(peer, state, pending)
		if sm.stopErr != nil {
			return
		}
	}
}

func (sm *SyncManager) retryInventory(retries requestRetries) {
	if len(retries) == 0 {
		return
	}
	active := sm.syncPeer.Load()
	current := sm.current()
	for peer, state := range sm.peerStates {
		items := retries[state.id]
		if len(items) == 0 || !peer.Connected() {
			continue
		}
		// A new sync source can take us out of inventory mode or
		// temporarily make a valid backup ineligible. Keep its only
		// announcement until the next sample after catch-up.
		if sm.phase != syncByInv || (peer != active && !current) {
			for _, item := range items {
				sm.deferInventory(state.id, item.Type, item.Hash)
			}
			continue
		}
		sm.retryFromPeer(peer, state, items)
		if sm.stopErr != nil {
			return
		}
	}
}

func (sm *SyncManager) retryFromPeer(peer *peerpkg.Peer, state *peerSyncState, items []wire.InvVect) {
	active := sm.syncPeer.Load()
	sm.updateRejectionTip(sm.chain.BestSnapshot())
	// The chain or pool may have caught up since the announcement.
	for i := range items {
		iv := &items[i]
		owners := sm.requestedBlocks
		if iv.Type == wire.InvTypeTx {
			owners = sm.requestedTxns
			if _, rejected := sm.rejectedTxns[iv.Hash]; rejected {
				continue
			}
		}
		// A new announcement may already have started the download.
		// Record a backup without extending the stall deadline.
		if owners.pending(state, iv.Hash) {
			continue
		}
		have, err := sm.haveInventory(iv)
		if iv.Type == wire.InvTypeBlock && peer == active && (err != nil || !have) {
			// Time waiting on our database is not a peer stall.
			sm.lastProgressTime = time.Now()
		}
		if err != nil {
			if sm.recordStorageFailure(err) {
				return
			}
			sm.deferInventory(state.id, iv.Type, iv.Hash)
			continue
		}
		if !have {
			state.requestQueue = append(state.requestQueue, iv)
		} else if iv.Type == wire.InvTypeBlock && sm.chain.IsKnownOrphan(&iv.Hash) {
			// The body is here but its missing parents still need
			// the same search a successful announcement would start.
			sm.requestOrphanParents(peer, &iv.Hash)
		}
	}
	// A departing peer can have both a full transaction window
	// and a full block window.
	for len(state.requestQueue) > 0 {
		sm.sendInventoryRequests(peer, state)
	}
}

// clearRequestedState releases ownership and returns any alternate
// announcements. Retry after selecting the new source, since a peer
// that used to be a backup may now be our only eligible sync peer.
// Keep local entries to recognize replies that are already in flight.
func (sm *SyncManager) clearRequestedState(state *peerSyncState) requestRetries {
	retries := make(requestRetries)
	for txHash := range state.requestedTxns {
		id := sm.requestedTxns.release(state, txHash)
		retries.add(id, wire.InvTypeTx, txHash)
	}
	for blockHash := range state.requestedBlocks {
		id := sm.requestedBlocks.release(state, blockHash)
		retries.add(id, wire.InvTypeBlock, blockHash)
	}
	return retries
}

// updateSyncPeer choose a new sync peer to replace the current one. If
// dcSyncPeer is true, this method will also disconnect the current sync peer.
// If we are in header first mode, any header state related to prefetching is
// also reset in preparation for the next sync peer.
func (sm *SyncManager) updateSyncPeer(dcSyncPeer bool) {
	log.Debugf("Updating sync peer, no progress for: %v",
		time.Since(sm.lastProgressTime))

	// First, disconnect the current sync peer if requested.
	if dcSyncPeer {
		sm.syncPeer.Load().Disconnect()
	}

	sm.resetHeaderState()
	sm.syncPeer.Store(nil)
	sm.startSync()
}

// checkOrphanFailures runs on the block handler. A failed child does
// not invalidate the accepted parent. Retry from its original source.
func (sm *SyncManager) checkOrphanFailures() bool {
	if sm.txMemPool == nil {
		return false
	}
	for _, failure := range sm.txMemPool.TakeOrphanFailures() {
		if sm.recordStorageFailure(failure.Err) {
			return true
		}
		id := int32(failure.Tag)
		if mempool.Tag(id) == failure.Tag {
			sm.deferInventory(id, wire.InvTypeTx, failure.Hash)
		}
	}
	return false
}

// handleTxMsg handles transaction messages from all peers.
func (sm *SyncManager) handleTxMsg(tmsg *txMsg) {
	peer := tmsg.peer
	state, exists := sm.peerStates[peer]
	if !exists {
		log.Warnf("Received tx message from unknown peer %s", peer)
		return
	}

	// NOTE:  BitcoinJ, and possibly other wallets, don't follow the spec of
	// sending an inventory message and allowing the remote peer to decide
	// whether or not they want to request the transaction via a getdata
	// message.  Unfortunately, the reference implementation permits
	// unrequested data, so it has allowed wallets that don't follow the
	// spec to proliferate.  While this is not ideal, there is no check here
	// to disconnect peers for sending unsolicited transactions to provide
	// interoperability.
	txHash := tmsg.tx.Hash()

	// A copy from another peer might already have been rejected.
	// Finish this peer's own request even when skipping processing.
	_, requested := state.requestedTxns[*txHash]
	delete(state.requestedTxns, *txHash)
	alternate := sm.requestedTxns.release(state, *txHash)
	if sm.txMemPool == nil {
		return
	}
	sm.updateRejectionTip(sm.chain.BestSnapshot())
	if _, exists = sm.rejectedTxns[*txHash]; exists {
		log.Debugf("Ignoring previously rejected "+
			"transaction %v from %s", txHash, peer)
		return
	}

	// Process the transaction to include validation, insertion in the
	// memory pool, orphan handling, etc.
	acceptedTxs, err := sm.txMemPool.ProcessTransaction(tmsg.tx,
		true, true, mempool.Tag(peer.ID()))

	if err != nil {
		var rule mempool.RuleError
		if database.IsStorageError(err) || !errutil.SingleCause(err) || !errors.As(err, &rule) {
			// Retry only a transaction we explicitly requested. There
			// may be no second announcement after a local read failure.
			log.Errorf("Failed to process transaction %v: %v",
				txHash, err)
			// A response can arrive during a checkpoint download.
			// The retry timer already waits for inventory mode.
			if !sm.recordStorageFailure(err) && requested {
				sm.deferInventory(state.id, wire.InvTypeTx, *txHash)
				sm.deferInventory(alternate, wire.InvTypeTx, *txHash)
			}
			return
		}
		limitAdd(sm.rejectedTxns, *txHash, struct{}{}, maxRejectedTxns)
		log.Debugf("Rejected transaction %v from %s: %v", txHash, peer, err)
		code, reason := mempool.ErrToRejectErr(err)
		peer.PushRejectMsg(wire.CmdTx, code, reason, txHash, false)
		return
	}

	if sm.checkOrphanFailures() {
		return
	}
	if sm.peerNotifier != nil {
		sm.peerNotifier.AnnounceNewTransactions(acceptedTxs)
	}
}

// current returns true if we believe we are synced with our peers, false if we
// still have blocks to check
func (sm *SyncManager) current() bool {
	if !sm.chain.IsCurrent() {
		return false
	}

	// Compare against one peer snapshot, even if the handler changes
	// peers between the nil check and the height lookup.
	peer := sm.syncPeer.Load()
	return peer == nil || sm.chain.BestSnapshot().Height >= peer.LastBlock()
}

// Operator actions such as invalidateblock can change the active chain
// outside the sync handler. Refresh once per batch or delivery and keep
// the cache exclusively on the handler goroutine. If the tip changes
// during admission, the next lookup also expires that result.
func (sm *SyncManager) updateRejectionTip(tip *blockchain.BestState) {
	if sm.rejectedTip != tip {
		clear(sm.rejectedTxns)
		sm.rejectedTip = tip
	}
}

// The chain owns the bounded orphan pool and the block bodies. Keep
// only the IDs needed for another download if a child's write fails.
type orphanSource struct {
	peer, alternate int32
}

// processBlock reconciles releases from the orphan pool for both local
// submissions and peer deliveries. A parent's write can succeed while
// the child's fails. The parent is then a duplicate and only the child
// can restart the branch. NeedsBlock filters out successful siblings.
func (sm *SyncManager) processBlock(block *btcutil.Block, flags blockchain.BehaviorFlags) (orphan, connected bool, err error) {
	before := sm.chain.BestSnapshot()
	connected, orphan, err = sm.chain.ProcessBlock(block, flags)
	// A transaction rejected at one tip can be valid at the next.
	// Local submission and partial success (a parent committed before
	// a child's write failed) can both change the tip.
	if after := sm.chain.BestSnapshot(); after != before {
		sm.updateRejectionTip(after)
		if err != nil {
			// ProcessBlock's first result is only defined on success.
			connected = sm.chain.MainChainHasBlock(block.Hash())
		}
	}
	if err != nil && sm.recordStorageFailure(err) {
		return orphan, connected, err
	}
	// A disconnect callback can run synchronously inside ProcessBlock.
	// Preserve the block's own result, but stop before continuing sync.
	if failure := sm.reacceptError(); failure != nil {
		sm.stopErr = failure
		return orphan, connected, err
	}
	if sm.checkOrphanFailures() {
		return orphan, connected, err
	}
	_, ruleErr := err.(blockchain.RuleError)
	for hash, source := range sm.orphanSources {
		if sm.chain.IsKnownOrphan(&hash) {
			continue
		}
		delete(sm.orphanSources, hash)
		if err != nil && !ruleErr {
			sm.deferInventory(source.peer, wire.InvTypeBlock, hash)
			sm.deferInventory(source.alternate, wire.InvTypeBlock, hash)
		}
	}
	return orphan, connected, err
}

// handleBlockMsg handles block messages from all peers.
func (sm *SyncManager) handleBlockMsg(bmsg *blockMsg) {
	peer := bmsg.peer
	state, exists := sm.peerStates[peer]
	if !exists {
		log.Warnf("Received block message from unknown peer %s", peer)
		return
	}

	// If we didn't ask for this block then the peer is misbehaving.
	blockHash := bmsg.block.Hash()
	_, requested := state.requestedBlocks[*blockHash]
	if !requested {
		// The regression test intentionally sends some blocks twice
		// to test duplicate block insertion fails.  Don't disconnect
		// the peer or ignore the block when we're in regression test
		// mode in this case so the chain code is actually fed the
		// duplicate blocks.
		if sm.chainParams != &chaincfg.RegressionNetParams {
			log.Warnf("Got unrequested block %v from %s -- "+
				"disconnecting", blockHash, peer.Addr())
			peer.Disconnect()
			return
		}
	}

	// Only the next block in a fully linked checkpoint batch is
	// eligible for fast addition. Advance the list after acceptance.
	behaviorFlags := blockchain.BFNone
	if sm.phase == syncHeaderBlocks && peer == sm.syncPeer.Load() {
		first := sm.headerList.Front()
		if first != nil && blockHash.IsEqual(first.Value.(*headerNode).hash) {
			behaviorFlags |= blockchain.BFFastAdd
		}
	}

	// Release the completed request. Keep the alternate source in case
	// a local write fails after receiving the block.
	delete(state.requestedBlocks, *blockHash)
	alternate := sm.requestedBlocks.release(state, *blockHash)

	// Process the block to include validation, best chain selection, orphan
	// handling, etc.
	isOrphan, connected, err := sm.processBlock(bmsg.block, behaviorFlags)
	if sm.stopErr != nil {
		return
	}
	if err != nil && connected {
		// Record progress for the committed parent and leave retries
		// for released children to processBlock.
		log.Errorf("Error after connecting block %v: %v", blockHash, err)
	} else if err != nil {
		// Only a rule error rejects a block. Local storage failures and
		// concurrent tip changes may require another download.
		if _, ok := err.(blockchain.RuleError); ok {
			log.Infof("Rejected block %v from %s: %v", blockHash,
				peer, err)
			code, reason := mempool.ErrToRejectErr(err)
			peer.PushRejectMsg(wire.CmdBlock, code, reason, blockHash, false)
		} else {
			log.Errorf("Failed to process block %v: %v",
				blockHash, err)
			// A temporary write error can leave the block on disk
			// without activating it. Recheck NeedsBlock on the next
			// inventory sample, even if a checkpoint download started
			// after this block was requested.
			if requested && peer.IsWitnessEnabled() {
				sm.deferInventory(state.id, wire.InvTypeBlock, *blockHash)
				sm.deferInventory(alternate, wire.InvTypeBlock, *blockHash)
			}
		}
		sm.advanceHeaderBlocks()
		return
	}

	// Meta-data about the new block this peer is reporting. We use this
	// below to update this peer's latest block height and the heights of
	// other peers based on their last announced block hash. This allows us
	// to dynamically update the block heights of peers, avoiding stale
	// heights when looking for a new sync peer. Upon acceptance of a block
	// or recognition of an orphan, we also use this information to update
	// the block heights over other peers who's invs may have been ignored
	// if we are actively syncing while the chain is not yet current or
	// who may have lost the lock announcement race.
	var heightUpdate int32
	var blkHashUpdate *chainhash.Hash

	// Request the parents for the orphan block from the peer that sent it.
	if isOrphan {
		if requested && peer.IsWitnessEnabled() {
			if sm.orphanSources == nil {
				sm.orphanSources = make(map[chainhash.Hash]orphanSource)
			}
			sm.orphanSources[*blockHash] = orphanSource{state.id, alternate}
		}

		// We've just received an orphan block from a peer. In order
		// to update the height of the peer, we try to extract the
		// block height from the scriptSig of the coinbase transaction.
		// Extraction is only attempted if the block's version is
		// high enough (ver 2+).
		header := &bmsg.block.MsgBlock().Header
		if blockchain.ShouldHaveSerializedBlockHeight(header) {
			coinbaseTx := bmsg.block.Transactions()[0]
			cbHeight, err := blockchain.ExtractCoinbaseHeight(coinbaseTx)
			if err != nil {
				log.Warnf("Unable to extract height from "+
					"coinbase tx: %v", err)
			} else {
				log.Debugf("Extracted height of %v from "+
					"orphan block", cbHeight)
				heightUpdate = cbHeight
				blkHashUpdate = blockHash
			}
		}

		// A checkpoint batch may arrive out of order. Avoid a second
		// parent search while its predecessors are still on the way.
		_, pending := sm.requestedBlocks[header.PrevBlock]
		if sm.phase != syncHeaderBlocks ||
			(!pending && !sm.chain.IsKnownOrphan(&header.PrevBlock)) {
			sm.requestOrphanParents(peer, blockHash)
		}
	} else {
		if peer == sm.syncPeer.Load() {
			sm.lastProgressTime = time.Now()
		}

		// When the block is not an orphan, log information about it and
		// update the chain state.
		sm.progressLogger.LogBlockHeight(bmsg.block, sm.chain)

		// Update this peer's latest block height, for future
		// potential sync node candidacy.
		best := sm.chain.BestSnapshot()
		heightUpdate = best.Height
		blkHashUpdate = &best.Hash
	}

	// Update the block height for this peer. But only send a message to
	// the server for updating peer heights if this is an orphan or our
	// chain is "current". This avoids sending a spammy amount of messages
	// if we're syncing the chain from scratch.
	if blkHashUpdate != nil && heightUpdate != 0 {
		peer.UpdateLastBlockHeight(heightUpdate)
		if sm.peerNotifier != nil && (isOrphan || sm.current()) {
			// The handler remains registered while adding this worker.
			// Give the notifier a private hash, not a pointer into the
			// chain's published best state.
			hash := *blkHashUpdate
			notifier := sm.peerNotifier
			sm.wg.Add(1)
			go func() {
				defer sm.wg.Done()
				notifier.UpdatePeerHeights(&hash, heightUpdate, peer)
			}()
		}
	}

	// If we are not in headers first mode, it's a good time to periodically
	// flush the blockchain cache because we don't expect new blocks immediately.
	if sm.phase == syncByInv {
		if err := sm.chain.FlushUtxoCache(blockchain.FlushPeriodic); err != nil {
			log.Errorf("Error while flushing the blockchain cache: %v", err)
			if sm.recordStorageFailure(err) {
				return
			}
		}
	}
	sm.continueSync()
}

// continueSync accounts for a connected block from either a peer or a
// local submission. A better source may have joined during the download.
func (sm *SyncManager) continueSync() {
	sm.advanceHeaderBlocks()
	if len(sm.peerStates) > 1 && sm.syncPeer.Load() != nil {
		sm.startSync()
	}
}

// advanceHeaderBlocks reconciles a verified header batch with the active
// chain. One insertion can connect several earlier orphans and blocks can
// also arrive through local submission while a request is outstanding.
func (sm *SyncManager) advanceHeaderBlocks() {
	if sm.phase != syncHeaderBlocks {
		return
	}
	retry := sm.retryHeaderLookup
	if retry {
		// Give the peer a full response interval after local recovery.
		sm.retryHeaderLookup = false
		sm.lastProgressTime = time.Now()
	}
	peer := sm.syncPeer.Load()
	state := sm.peerStates[peer]
	best := sm.chain.BestSnapshot()
	for front := sm.headerList.Front(); front != nil; front = sm.headerList.Front() {
		node := front.Value.(*headerNode)
		if node.height > best.Height || !sm.chain.MainChainHasBlock(node.hash) {
			break
		}

		// Keep per-peer records for outstanding replies to locally
		// satisfied requests, but stop suppressing retries globally.
		sm.requestedBlocks.release(state, *node.hash)
		if sm.startHeader == front {
			sm.startHeader = front.Next()
		}
		sm.headerList.Remove(front)
		sm.lastProgressTime = time.Now()
	}

	first := sm.headerList.Front()
	if first == nil {
		sm.requestFromTip(peer, best)
		return
	}
	if sm.startHeader != nil && (retry || first == sm.startHeader ||
		len(state.requestedBlocks) < minInFlightBlocks) {
		sm.fetchHeaderBlocks()
	}

	// A notfound or a rejected block can leave a hole in a batch.
	// Header mode ignores inv messages, so resume ordinary requests
	// from the actual chain tip when the next block is unavailable.
	hash := first.Value.(*headerNode).hash
	if first == sm.startHeader || sm.requestedBlocks[*hash].owner != nil {
		return
	}
	needed, err := sm.chain.NeedsBlock(hash)
	if err != nil {
		if sm.recordStorageFailure(err) {
			return
		}
		log.Warnf("Failed to check missing header block %s: %v", hash, err)
		sm.retryHeaderLookup = true
		return
	}
	if !needed {
		return
	}
	sm.resetHeaderState()
	locator := sm.chain.BlockLocatorFromHash(&best.Hash)
	requestBlocks(peer, locator, &zeroHash)
}

// fetchHeaderBlocks creates and sends a request to the syncPeer for the next
// list of blocks to be downloaded based on the current list of headers.
func (sm *SyncManager) fetchHeaderBlocks() {
	// Nothing to do if there is no start header.
	if sm.startHeader == nil {
		log.Warnf("fetchHeaderBlocks called with no start header")
		return
	}

	syncPeer := sm.syncPeer.Load()
	state := sm.peerStates[syncPeer]
	// Bound the whole window, including requests left from the previous
	// batch. A refill must not evict blocks that are still in flight.
	slots := maxRequestedBlocks - len(state.requestedBlocks)
	if slots <= 0 {
		return
	}
	kind := wire.InvTypeBlock
	if syncPeer.IsWitnessEnabled() {
		kind = wire.InvTypeWitnessBlock
	}
	size := min(slots, sm.headerList.Len())
	gdmsg := wire.NewMsgGetDataSizeHint(uint(size))
	// Only advance the cursor after a successful membership check.
	// An earlier part of the batch can still be sent on a read error.
	for ; sm.startHeader != nil && len(gdmsg.InvList) < slots; sm.startHeader = sm.startHeader.Next() {
		node := sm.startHeader.Value.(*headerNode)
		if sm.requestedBlocks[*node.hash].owner == state {
			continue
		}
		iv := wire.NewInvVect(kind, node.hash)
		haveInv, err := sm.haveInventory(iv)
		if err != nil {
			if sm.recordStorageFailure(err) {
				return
			}
			log.Warnf("Failed to check inventory for block %s: %v",
				node.hash, err)
			sm.retryHeaderLookup = true
			break
		}
		if !haveInv {
			if err := gdmsg.AddInvVect(iv); err != nil {
				log.Warnf("Could not queue header block %s: %v", node.hash, err)
				break
			}
			sm.requestedBlocks.add(state, state.requestedBlocks,
				*node.hash, maxRequestedBlocks)
		}
	}
	if len(gdmsg.InvList) > 0 {
		syncPeer.QueueMessage(gdmsg, nil)
	}
}

// handleHeadersMsg handles block header messages from all peers.  Headers are
// requested when performing a headers-first sync.
func (sm *SyncManager) handleHeadersMsg(hmsg *headersMsg) {
	peer := hmsg.peer
	_, exists := sm.peerStates[peer]
	if !exists {
		log.Warnf("Received headers message from unknown peer %s", peer)
		return
	}

	// The remote peer is misbehaving if we didn't request headers.
	msg := hmsg.headers
	numHeaders := len(msg.Headers)
	if sm.phase == syncByInv {
		log.Warnf("Got %d unrequested headers from %s -- "+
			"disconnecting", numHeaders, peer.Addr())
		peer.Disconnect()
		return
	}

	// A response from a previous sync peer may already be queued.
	// Once the checkpoint is linked, only block data can advance it.
	if peer != sm.syncPeer.Load() || sm.phase != syncHeaders || numHeaders == 0 {
		return
	}

	// Process all of the received headers ensuring each one connects to the
	// previous and that checkpoints match.
	receivedCheckpoint := false
	var finalHash *chainhash.Hash
	for _, blockHeader := range msg.Headers {
		blockHash := blockHeader.BlockHash()
		finalHash = &blockHash

		// Ensure there is a previous header to compare against.
		prevNodeEl := sm.headerList.Back()
		if prevNodeEl == nil {
			log.Warnf("Header list does not contain a previous" +
				"element as expected -- disconnecting peer")
			peer.Disconnect()
			return
		}

		// Ensure the header properly connects to the previous one and
		// add it to the list of headers.
		node := headerNode{hash: &blockHash}
		prevNode := prevNodeEl.Value.(*headerNode)
		if prevNode.hash.IsEqual(&blockHeader.PrevBlock) {
			node.height = prevNode.height + 1
			e := sm.headerList.PushBack(&node)
			if sm.startHeader == nil {
				sm.startHeader = e
			}
		} else {
			log.Warnf("Received block header that does not "+
				"properly connect to the chain from peer %s "+
				"-- disconnecting", peer.Addr())
			peer.Disconnect()
			return
		}

		// Verify the header at the next checkpoint height matches.
		if node.height == sm.nextCheckpoint.Height {
			if node.hash.IsEqual(sm.nextCheckpoint.Hash) {
				receivedCheckpoint = true
				log.Infof("Verified downloaded block "+
					"header against checkpoint at height "+
					"%d/hash %s", node.height, node.hash)
			} else {
				log.Warnf("Block header at height %d/hash "+
					"%s from peer %s does NOT match "+
					"expected checkpoint hash of %s -- "+
					"disconnecting", node.height,
					node.hash, peer.Addr(),
					sm.nextCheckpoint.Hash)
				peer.Disconnect()
				return
			}
			break
		}
	}

	// Valid, nonempty batches count as progress even before the
	// first block can be requested.
	sm.lastProgressTime = time.Now()

	// When this header is a checkpoint, switch to fetching the blocks for
	// all of the headers since the last checkpoint.
	if receivedCheckpoint {
		// Since the first entry of the list is always the final block
		// that is already in the database and is only used to ensure
		// the next header links properly, it must be removed before
		// fetching the blocks.
		sm.headerList.Remove(sm.headerList.Front())
		sm.phase = syncHeaderBlocks
		log.Infof("Received %v block headers: Fetching blocks",
			sm.headerList.Len())
		sm.progressLogger.SetLastLogTime(time.Now())
		sm.advanceHeaderBlocks()
		return
	}

	// This header is not a checkpoint, so request the next batch of
	// headers starting from the latest known header and ending with the
	// next checkpoint.
	locator := blockchain.BlockLocator([]*chainhash.Hash{finalHash})
	err := peer.PushGetHeadersMsg(locator, sm.nextCheckpoint.Hash)
	if err != nil {
		log.Warnf("Failed to send getheaders message to "+
			"peer %s: %v", peer.Addr(), err)
		return
	}
}

// handleNotFoundMsg handles notfound messages from all peers.
func (sm *SyncManager) handleNotFoundMsg(nfmsg *notFoundMsg) {
	peer := nfmsg.peer
	state, exists := sm.peerStates[peer]
	if !exists {
		log.Warnf("Received notfound message from unknown peer %s", peer)
		return
	}
	missingBlock := false
	retries := make(requestRetries)
	for _, inv := range nfmsg.notFound.InvList {
		if batch := sm.deferred[state.id]; batch != nil {
			item := wire.InvVect{Type: inv.Type &^ wire.InvWitnessFlag, Hash: inv.Hash}
			if batch.wanted[item] {
				batch.wanted[item] = false
			}
		}
		switch inv.Type {
		case wire.InvTypeWitnessBlock, wire.InvTypeBlock:
			if src, ok := sm.orphanSources[inv.Hash]; ok {
				if src.peer == state.id {
					src.peer = 0
				}
				if src.alternate == state.id {
					src.alternate = 0
				}
				sm.orphanSources[inv.Hash] = src
			}
			if sm.requestedBlocks[inv.Hash].owner == state {
				missingBlock = true
			}
			delete(state.requestedBlocks, inv.Hash)
			id := sm.requestedBlocks.release(state, inv.Hash)
			retries.add(id, wire.InvTypeBlock, inv.Hash)
		case wire.InvTypeWitnessTx, wire.InvTypeTx:
			delete(state.requestedTxns, inv.Hash)
			id := sm.requestedTxns.release(state, inv.Hash)
			retries.add(id, wire.InvTypeTx, inv.Hash)
		}
	}
	if missingBlock {
		sm.advanceHeaderBlocks()
	}
	sm.retryInventory(retries)
}

// haveInventory returns whether or not the inventory represented by the passed
// inventory vector is known.  This includes checking all of the various places
// inventory can be when it is in different states such as blocks that are part
// of the main chain, on a side chain, in the orphan pool, and transactions that
// are in the memory pool (either the main pool or orphan pool).
func (sm *SyncManager) haveInventory(invVect *wire.InvVect) (bool, error) {
	switch invVect.Type {
	case wire.InvTypeWitnessBlock:
		fallthrough
	case wire.InvTypeBlock:
		// A stored candidate can still need a retry after a failed
		// local write. An ordinary side branch needs no second copy.
		needed, err := sm.chain.NeedsBlock(&invVect.Hash)
		if err != nil {
			return false, err
		}
		return !needed, nil

	case wire.InvTypeWitnessTx:
		fallthrough
	case wire.InvTypeTx:
		// Without a local pool, skip transaction downloads just as we
		// skip inventory types we do not process.
		if sm.txMemPool == nil {
			return true, nil
		}
		// Ask the transaction memory pool if the transaction is known
		// to it in any form (main pool or orphan).
		if sm.txMemPool.HaveTransaction(&invVect.Hash) {
			return true, nil
		}

		// Check if the transaction exists from the point of view of the
		// end of the main chain.  Note that this is only a best effort
		// since it is expensive to check existence of every output and
		// the only purpose of this check is to avoid downloading
		// already known transactions.  Only the first two outputs are
		// checked because the vast majority of transactions consist of
		// two outputs where one is some form of "pay-to-somebody-else"
		// and the other is a change output.
		prevOut := wire.OutPoint{Hash: invVect.Hash}
		for i := uint32(0); i < 2; i++ {
			prevOut.Index = i
			entry, err := sm.chain.FetchUtxoEntry(prevOut)
			if err != nil {
				return false, err
			}
			if entry != nil && !entry.IsSpent() {
				return true, nil
			}
		}

		return false, nil
	}

	// The requested inventory is an unsupported type, so just claim
	// it is known to avoid requesting it.
	return true, nil
}

// handleInvMsg handles inv messages from all peers.
// We examine the inventory advertised by the remote peer and act accordingly.
func (sm *SyncManager) handleInvMsg(imsg *invMsg) {
	peer := imsg.peer
	state, exists := sm.peerStates[peer]
	if !exists {
		log.Warnf("Received inv message from unknown peer %s", peer)
		return
	}

	// Attempt to find the final block in the inventory list.  There may
	// not be one.
	lastBlock := -1
	invVects := imsg.inv.InvList
	for i := len(invVects) - 1; i >= 0; i-- {
		if invVects[i].Type&^wire.InvWitnessFlag == wire.InvTypeBlock {
			lastBlock = i
			break
		}
	}

	syncPeer := sm.syncPeer.Load()
	witness := peer.IsWitnessEnabled()
	current := sm.current()

	// If this inv contains a block announcement, and this isn't coming from
	// our current sync peer or we're current, then update the last
	// announced block for this peer. We'll use this information later to
	// update the heights of peers based on blocks we've accepted that they
	// previously announced.
	if lastBlock != -1 && (peer != syncPeer || current) {
		peer.UpdateLastAnnouncedBlock(&invVects[lastBlock].Hash)
	}

	// Ignore invs from peers that aren't the sync if we are not current.
	// Helps prevent fetching a mass of orphans.
	if peer != syncPeer && !current {
		return
	}

	// If our chain is current and a peer announces a block we already
	// know of, then update their current block height.
	if lastBlock != -1 && current {
		blkHeight, err := sm.chain.BlockHeightByHash(&invVects[lastBlock].Hash)
		if err == nil {
			peer.UpdateLastBlockHeight(blkHeight)
		}
	}

	sm.updateRejectionTip(sm.chain.BestSnapshot())
	// Request the advertised inventory if we don't already have it.  Also,
	// request parent blocks of orphans if we receive one we already have.
	// Finally, attempt to detect potential stalls due to long side chains
	// we already have and request more blocks to prevent them.
	for i, iv := range invVects {
		// The witness flag affects the encoding of a request, not the
		// identity of the block or transaction being announced.
		kind := iv.Type &^ wire.InvWitnessFlag
		switch kind {
		case wire.InvTypeBlock, wire.InvTypeTx:
		default:
			continue
		}

		// Add the inventory to the cache of known inventory
		// for the peer.
		peer.AddKnownInventory(iv)

		// Ignore inventory when we're in headers-first mode.
		if sm.phase != syncByInv {
			continue
		}

		// Request the inventory if we don't already have it.
		haveInv, err := sm.haveInventory(iv)
		if err != nil {
			if sm.recordStorageFailure(err) {
				return
			}
			log.Warnf("Unexpected failure when checking for "+
				"existing inventory during inv message "+
				"processing: %v", err)
			if kind != wire.InvTypeBlock || witness {
				sm.deferInventory(state.id, kind, iv.Hash)
			}
			continue
		}
		if !haveInv {
			if kind == wire.InvTypeTx {
				// Skip the transaction if it has already been
				// rejected.
				if _, exists := sm.rejectedTxns[iv.Hash]; exists {
					continue
				}
			}

			// Ignore block invs from non-witness enabled
			// peers, as after segwit activation we only want to
			// download from peers that can provide us full witness
			// data for blocks.
			if !witness && kind == wire.InvTypeBlock {
				continue
			}

			// Add it to the request queue.
			state.requestQueue = append(state.requestQueue, iv)
			continue
		}

		if kind == wire.InvTypeBlock {
			// A repeated orphan announcement can signal the end of
			// one batch of parents and the start of the next.
			if sm.chain.IsKnownOrphan(&iv.Hash) {
				sm.requestOrphanParents(peer, &iv.Hash)
				continue
			}

			// We already have the final block advertised by this
			// inventory message, so force a request for more.  This
			// should only happen if we're on a really long side
			// chain.
			if i == lastBlock {
				// Request blocks after this one up to the
				// final one the remote peer knows about (zero
				// stop hash).
				locator := sm.chain.BlockLocatorFromHash(&iv.Hash)
				requestBlocks(peer, locator, &zeroHash)
			}
		}
	}

	sm.sendInventoryRequests(peer, state)
}

// sendInventoryRequests sends at most one getdata message.
func (sm *SyncManager) sendInventoryRequests(peer *peerpkg.Peer, state *peerSyncState) {
	// Compact the selected pointers into the consumed prefix of the
	// queue. Duplicate announcements need no outgoing allocation.
	queue := state.requestQueue
	selected := queue[:0]
	consumed := 0
	for consumed < len(queue) && len(selected) < wire.MaxInvPerMsg {
		iv := queue[consumed]
		consumed++

		kind := iv.Type &^ wire.InvWitnessFlag
		switch kind {
		case wire.InvTypeBlock:
			if sm.requestedBlocks.pending(state, iv.Hash) {
				continue
			}
			sm.requestedBlocks.add(state, state.requestedBlocks,
				iv.Hash, maxRequestedBlocks)
		case wire.InvTypeTx:
			if sm.requestedTxns.pending(state, iv.Hash) {
				continue
			}
			sm.requestedTxns.add(state, state.requestedTxns,
				iv.Hash, maxRequestedTxns)
		default:
			continue
		}

		selected = append(selected, iv)
	}
	state.requestQueue = queue[consumed:]
	if len(state.requestQueue) == 0 {
		state.requestQueue = nil
	}
	if len(selected) == 0 {
		return
	}

	// Copy only the vectors that fit this message. The wire encoding
	// belongs to this connection, not to the original announcement.
	flag := wire.InvType(0)
	if peer.IsWitnessEnabled() {
		flag = wire.InvWitnessFlag
	}
	items := make([]wire.InvVect, len(selected))
	msg := &wire.MsgGetData{InvList: make([]*wire.InvVect, len(items))}
	for i, iv := range selected {
		items[i] = *iv
		items[i].Type = iv.Type&^wire.InvWitnessFlag | flag
		msg.InvList[i] = &items[i]
	}
	if len(state.requestQueue) > 0 {
		// Only a partial batch still shares the queue's backing array.
		clear(queue[:consumed])
	}
	peer.QueueMessage(msg, nil)
}

// StorageFailed closes when the node must stop processing blocks because
// storage is full or the database reports corruption. Stop returns the cause.
func (sm *SyncManager) StorageFailed() <-chan struct{} {
	return sm.storageFailed
}

// A disconnect can occur before Start or outside the block handler. A
// closed channel lets both the handler and later callbacks observe the
// first failure without consuming the signal needed by the other.
func (sm *SyncManager) reacceptError() error {
	select {
	case <-sm.reacceptFailed:
		return sm.reacceptErr
	default:
		return nil
	}
}

// recordStorageFailure is called only from the block handler. Local
// database errors are independent of block and transaction validity.
func (sm *SyncManager) recordStorageFailure(err error) bool {
	if !database.IsStorageUnavailable(err) {
		return false
	}
	sm.stopErr = fmt.Errorf("block storage failure: %w", err)
	return true
}

// blockHandler is the main handler for the sync manager.  It must be run as a
// goroutine.  It processes block and inv messages in a separate goroutine
// from the peer handlers so the block (MsgBlock) messages are handled by a
// single thread without needing to lock memory data structures.  This is
// important because the sync manager controls which blocks are needed and how
// the fetching should proceed.
func (sm *SyncManager) blockHandler() {
	defer sm.wg.Done()
	stallTicker := time.NewTicker(stallSampleInterval)
	defer stallTicker.Stop()
	var orphanFailures <-chan struct{}
	if sm.txMemPool != nil {
		orphanFailures = sm.txMemPool.OrphanFailuresReady()
	}

out:
	for {
		select {
		case m, ok := <-sm.msgChan:
			if !ok {
				break out
			}
			if atomic.LoadInt32(&sm.shutdown) != 0 {
				cancelQueued(m)
				break out
			}
			// A queued request and a fatal storage notification can
			// both be ready. Do not start new work in that case.
			if err := sm.reacceptError(); err != nil {
				sm.stopErr = err
			} else {
				select {
				case <-orphanFailures:
					sm.checkOrphanFailures()
				default:
				}
			}
			if sm.stopErr != nil {
				cancelQueued(m)
				break
			}
			switch msg := m.(type) {
			case *newPeerMsg:
				sm.handleNewPeerMsg(msg.peer)

			case *txMsg:
				sm.handleTxMsg(msg)
				signalProcessed(msg.reply)

			case *blockMsg:
				sm.handleBlockMsg(msg)
				signalProcessed(msg.reply)

			case *invMsg:
				sm.handleInvMsg(msg)

			case *headersMsg:
				sm.handleHeadersMsg(msg)

			case *notFoundMsg:
				sm.handleNotFoundMsg(msg)

			case *donePeerMsg:
				sm.handleDonePeerMsg(msg.peer)

			case getSyncPeerMsg:
				var peerID int32
				if peer := sm.syncPeer.Load(); peer != nil {
					peerID = peer.ID()
				}
				msg.reply <- peerID

			case processBlockMsg:
				isOrphan, connected, err := sm.processBlock(msg.block, msg.flags)
				if sm.stopErr == nil && (connected || (err == nil && !isOrphan)) {
					sm.continueSync()
				}
				msg.reply <- processBlockResponse{
					isOrphan: isOrphan,
					err:      err,
				}

			case isCurrentMsg:
				msg.reply <- sm.current()

			case pauseMsg:
				// The queue is buffered. Confirm exclusive access only
				// after handling all messages ahead of this pause.
				close(msg.paused)
				// Local submissions can still promote orphans. Record
				// transient failures without resuming queued work.
			paused:
				for sm.stopErr == nil {
					select {
					case <-msg.unpause:
						break paused
					case <-sm.reacceptFailed:
						sm.stopErr = sm.reacceptErr
					case <-orphanFailures:
						sm.checkOrphanFailures()
					case <-sm.quit:
						break out
					}
				}

			default:
				log.Warnf("Invalid message type in block "+
					"handler: %T", msg)
			}
		case <-orphanFailures:
			sm.checkOrphanFailures()
		case <-sm.reacceptFailed:
			sm.stopErr = sm.reacceptErr

		case <-stallTicker.C:
			sm.handleStallSample()

		case <-sm.quit:
			break out
		}
		// Inventory reads on a stall tick can fail just like reads while
		// handling a message. Finish any reply before notifying the owner.
		// Stop waits for this goroutine, so it must run separately.
		if sm.stopErr != nil {
			log.Errorf("Stopping sync manager: %v", sm.stopErr)
			close(sm.storageFailed)
			go sm.Stop()
			break out
		}
	}

	// A fatal error can initiate shutdown here before the server
	// has had a chance to drain external chain updates.
	if sm.beforeFinalFlush != nil {
		sm.beforeFinalFlush()
	}
	log.Debug("Block handler shutting down: flushing blockchain caches...")
	if err := sm.chain.FlushUtxoCache(blockchain.FlushRequired); err != nil {
		sm.stopErr = errors.Join(sm.stopErr, fmt.Errorf("flush UTXO cache: %w", err))
		log.Errorf("Error while flushing blockchain caches: %v", err)
	}

	log.Trace("Block handler done")
}

// handleBlockchainNotification handles notifications from blockchain.  It does
// things such as request orphan block parents and relay accepted blocks to
// connected peers.
func (sm *SyncManager) handleBlockchainNotification(notification *blockchain.Notification) {
	switch notification.Type {
	// A block has been accepted into the block chain.  Relay it to other
	// peers.
	case blockchain.NTBlockAccepted:
		// Don't relay if we are not current. Other peers that are
		// current should already know about it.
		if sm.peerNotifier == nil || !sm.current() {
			return
		}

		block, ok := notification.Data.(*btcutil.Block)
		if !ok {
			log.Warnf("Chain accepted notification is not a block.")
			break
		}

		// Generate the inventory vector and relay it.
		iv := wire.NewInvVect(wire.InvTypeBlock, block.Hash())
		sm.peerNotifier.RelayInventory(iv, block.MsgBlock().Header)

	// A block has been connected to the main block chain.
	case blockchain.NTBlockConnected:
		// The pool is normally empty during initial sync. A disconnect
		// or a local submission can populate it while catching up.
		current := sm.current()
		if !current && (sm.txMemPool == nil || sm.txMemPool.IsEmpty()) {
			return
		}

		block, ok := notification.Data.(*btcutil.Block)
		if !ok {
			log.Warnf("Chain connected notification is not a block.")
			break
		}

		// Start or recover the fee window before processing orphans.
		// Transactions admitted by this block are observed immediately
		// by the pool and must count if mined in a subsequent block.
		if current && sm.feeEstimator != nil {
			err := sm.feeEstimator.RegisterBlock(block)

			// RPC, mempool and the server's saved state all use this
			// instance. Restart its window at the first current block.
			if err != nil {
				log.Warnf("Restarting fee estimation at height %d: %v", block.Height(), err)
				sm.feeEstimator.Reset(block)
			}
		}

		if sm.txMemPool == nil && sm.peerNotifier == nil {
			return
		}
		// Remove all of the transactions (except the coinbase) in the
		// connected block from the transaction pool.  Secondly, remove any
		// transactions which are now double spends as a result of these
		// new transactions.  Finally, remove any transaction that is
		// no longer an orphan. Transactions which depend on a confirmed
		// transaction are NOT removed recursively because they are still
		// valid.
		for _, tx := range block.Transactions()[1:] {
			if sm.txMemPool != nil {
				sm.txMemPool.RemoveTransaction(tx, false)
				sm.txMemPool.RemoveDoubleSpends(tx)
				sm.txMemPool.RemoveOrphan(tx)
			}
			if sm.peerNotifier != nil {
				sm.peerNotifier.TransactionConfirmed(tx)
			}
			if sm.txMemPool != nil {
				acceptedTxs := sm.txMemPool.ProcessOrphans(tx)
				if current && sm.peerNotifier != nil {
					sm.peerNotifier.AnnounceNewTransactions(acceptedTxs)
				}
			}
		}

	// A block has been disconnected from the main block chain.
	case blockchain.NTBlockDisconnected:
		block, ok := notification.Data.(*btcutil.Block)
		if !ok {
			log.Warnf("Chain disconnected notification is not a block.")
			break
		}

		// Reinsert non-coinbase transactions. Roll back the fee
		// estimator independently of whether a pool was configured.
		if sm.txMemPool != nil {
			for _, tx := range block.Transactions()[1:] {
				if sm.reacceptError() != nil {
					break
				}
				missing, _, err := sm.txMemPool.MaybeAcceptTransaction(tx, false, false)
				if err != nil || len(missing) != 0 {
					// Also remove any remaining dependent transactions.
					sm.txMemPool.RemoveTransaction(tx, true)
				}
				if database.IsStorageUnavailable(err) {
					// An operator can drive this callback outside the
					// block handler. Retain the first failure without
					// waiting for the handler or racing its stopErr.
					sm.reacceptOnce.Do(func() {
						sm.reacceptErr = fmt.Errorf("restore disconnected transaction %s: %w", tx.Hash(), err)
						close(sm.reacceptFailed)
					})
					break
				}
			}
		}

		// Rollback previous block recorded by the fee estimator.
		if sm.feeEstimator != nil {
			err := sm.feeEstimator.Rollback(block.Hash())
			// Blocks skipped during catch-up were never sampled. Only
			// reset if the estimator cannot undo its own tip.
			if err != nil && sm.feeEstimator.LastKnownHeight() == block.Height() {
				sm.feeEstimator.Reset(nil)
			}
		}
	}
}

// ErrShutdown reports that a block could not be processed before shutdown.
var ErrShutdown = errors.New("sync manager shutting down")

// signalProcessed acknowledges a peer message if completion was requested.
func signalProcessed(done chan<- struct{}) {
	if done != nil {
		done <- struct{}{}
	}
}

// cancelQueued completes requests which will never reach the handler.
// Only the receiver of a queued message owns its reply.
func cancelQueued(m interface{}) {
	switch msg := m.(type) {
	case *txMsg:
		signalProcessed(msg.reply)
	case *blockMsg:
		signalProcessed(msg.reply)
	case getSyncPeerMsg:
		msg.reply <- 0
	case processBlockMsg:
		msg.reply <- processBlockResponse{err: ErrShutdown}
	case isCurrentMsg:
		msg.reply <- false
	case pauseMsg:
		close(msg.paused)
	}
}

// enqueue hands a request to the handler or completes it locally during
// shutdown. Stop closes quit before waiting for a full queue to unblock.
func (sm *SyncManager) enqueue(m interface{}) {
	sm.sendMu.RLock()
	if atomic.LoadInt32(&sm.shutdown) == 0 {
		select {
		case sm.msgChan <- m:
			sm.sendMu.RUnlock()
			return
		case <-sm.quit:
		}
	}
	sm.sendMu.RUnlock()
	cancelQueued(m)
}

// NewPeer informs the sync manager of a newly active peer.
func (sm *SyncManager) NewPeer(peer *peerpkg.Peer) {
	sm.enqueue(&newPeerMsg{peer: peer})
}

// QueueTx adds the passed transaction message and peer to the block handling
// queue. Responds to the done channel argument after the tx message is
// processed. Pass nil to omit the notification. Otherwise supply a
// buffered channel or a waiting receiver so completion can also be
// delivered immediately during shutdown.
func (sm *SyncManager) QueueTx(tx *btcutil.Tx, peer *peerpkg.Peer, done chan struct{}) {
	sm.enqueue(&txMsg{tx: tx, peer: peer, reply: done})
}

// QueueBlock adds the passed block message and peer to the block handling
// queue. Responds to the done channel argument after the block message is
// processed. Pass nil to omit the notification. Otherwise supply a
// buffered channel or a waiting receiver so completion can also be
// delivered immediately during shutdown.
func (sm *SyncManager) QueueBlock(block *btcutil.Block, peer *peerpkg.Peer, done chan struct{}) {
	sm.enqueue(&blockMsg{block: block, peer: peer, reply: done})
}

// QueueInv adds the passed inv message and peer to the block handling queue.
func (sm *SyncManager) QueueInv(inv *wire.MsgInv, peer *peerpkg.Peer) {
	sm.enqueue(&invMsg{inv: inv, peer: peer})
}

// QueueHeaders adds the passed headers message and peer to the block handling
// queue.
func (sm *SyncManager) QueueHeaders(headers *wire.MsgHeaders, peer *peerpkg.Peer) {
	sm.enqueue(&headersMsg{headers: headers, peer: peer})
}

// QueueNotFound adds the passed notfound message and peer to the block handling
// queue.
func (sm *SyncManager) QueueNotFound(notFound *wire.MsgNotFound, peer *peerpkg.Peer) {
	sm.enqueue(&notFoundMsg{notFound: notFound, peer: peer})
}

// DonePeer informs the blockmanager that a peer has disconnected.
func (sm *SyncManager) DonePeer(peer *peerpkg.Peer) {
	sm.enqueue(&donePeerMsg{peer: peer})
}

// Start begins the core block handler which processes block and inv messages.
func (sm *SyncManager) Start() {
	sm.sendMu.RLock()
	defer sm.sendMu.RUnlock()
	if atomic.LoadInt32(&sm.shutdown) != 0 || !atomic.CompareAndSwapInt32(&sm.started, 0, 1) {
		return
	}

	log.Trace("Starting sync manager")
	sm.wg.Add(1)
	go sm.blockHandler()
}

// Stop gracefully shuts down the sync manager by stopping all asynchronous
// handlers and waiting for them to finish. All callers receive the result
// of the final cache flush, including calls after shutdown.
func (sm *SyncManager) Stop() error {
	sm.stopOnce.Do(func() {
		atomic.StoreInt32(&sm.shutdown, 1)
		log.Infof("Sync manager shutting down")
		close(sm.quit)
		// All in-flight senders can now finish, including requests blocked
		// behind a paused handler. Complete requests left in the queue even
		// when Stop raced with Start.
		sm.sendMu.Lock()
		close(sm.msgChan)
		sm.sendMu.Unlock()
		for m := range sm.msgChan {
			cancelQueued(m)
		}
		sm.wg.Wait()

		// Let the last block finish its notifications, then detach even
		// if the chain will outlive this manager.
		if sm.subscription != nil {
			<-sm.subscription.Cancel()
		}
		// An external disconnect may have finished after the handler
		// stopped, or before it started.
		if err := sm.reacceptError(); err != nil && !errors.Is(sm.stopErr, err) {
			sm.stopErr = errors.Join(sm.stopErr, err)
		}

		// DonePeer can be left in the cancelled queue. Release the
		// remaining peers and their work without initiating retries.
		for _, state := range sm.peerStates {
			sm.removePeerOrphans(state)
		}
		// A local submission can promote a peer's orphan between the
		// last sync event and shutdown. Drain after removing the peer
		// orphans so no remaining one can be promoted concurrently.
		// Preserve fatal storage errors alongside any checkpoint error.
		if sm.txMemPool != nil {
			for _, failure := range sm.txMemPool.TakeOrphanFailures() {
				if database.IsStorageUnavailable(failure.Err) {
					sm.stopErr = errors.Join(sm.stopErr,
						fmt.Errorf("orphan transaction %s: %w", failure.Hash, failure.Err))
				}
			}
		}
		sm.syncPeer.Store(nil)
		sm.peerStates = nil
		sm.requestedTxns = nil
		sm.requestedBlocks = nil
		sm.orphanSources = nil
		sm.deferred, sm.deferredCount = nil, 0
		sm.rejectedTxns = nil
		sm.rejectedTip = nil
		sm.resetHeaderState()
	})
	return sm.stopErr
}

// SyncPeerID returns the ID of the current sync peer, or 0 if there is none.
func (sm *SyncManager) SyncPeerID() int32 {
	reply := make(chan int32, 1)
	sm.enqueue(getSyncPeerMsg{reply: reply})
	return <-reply
}

// ProcessBlock makes use of ProcessBlock on an internal instance of a block
// chain.
func (sm *SyncManager) ProcessBlock(block *btcutil.Block, flags blockchain.BehaviorFlags) (bool, error) {
	reply := make(chan processBlockResponse, 1)
	sm.enqueue(processBlockMsg{block: block, flags: flags, reply: reply})
	response := <-reply
	return response.isOrphan, response.err
}

// IsCurrent returns whether or not the sync manager believes it is synced with
// the connected peers.
func (sm *SyncManager) IsCurrent() bool {
	reply := make(chan bool, 1)
	sm.enqueue(isCurrentMsg{reply: reply})
	return <-reply
}

// Pause waits for the handler to finish earlier requests, then pauses it
// until the returned channel is closed. Shutdown releases waiting callers.
//
// Note that while paused, all peer and block processing is halted.  The
// message sender should avoid pausing the sync manager for long durations.
func (sm *SyncManager) Pause() chan<- struct{} {
	paused := make(chan struct{})
	resume := make(chan struct{})
	sm.enqueue(pauseMsg{paused: paused, unpause: resume})
	<-paused
	return resume
}

// New constructs a new SyncManager. Use Start to begin processing asynchronous
// block, tx, and inv updates.
func New(config *Config) (*SyncManager, error) {
	if config == nil || config.Chain == nil {
		return nil, errors.New("sync manager requires a chain")
	}
	if config.MaxPeers < 0 || config.MaxPeers > MaxPeerCount {
		return nil, fmt.Errorf("maxpeers must be between 0 and %d", MaxPeerCount)
	}
	params := config.ChainParams
	if params == nil {
		params = config.Chain.ChainParams()
	}
	sm := SyncManager{
		peerNotifier:       config.PeerNotifier,
		chain:              config.Chain,
		txMemPool:          config.TxMemPool,
		chainParams:        params,
		disableCheckpoints: config.DisableCheckpoints,
		rejectedTxns:       make(map[chainhash.Hash]struct{}),
		rejectedTip:        config.Chain.BestSnapshot(),
		requestedTxns:      make(requestOwners),
		requestedBlocks:    make(requestOwners),
		peerStates:         make(map[*peerpkg.Peer]*peerSyncState),
		progressLogger:     newBlockProgressLogger("Processed", log),
		msgChan:            make(chan interface{}, config.MaxPeers*messagesPerPeer),
		headerList:         list.New(),
		quit:               make(chan struct{}),
		storageFailed:      make(chan struct{}),
		reacceptFailed:     make(chan struct{}),
		beforeFinalFlush:   config.BeforeFinalFlush,
		feeEstimator:       config.FeeEstimator,
	}

	if config.DisableCheckpoints {
		log.Info("Checkpoints are disabled")
	}

	sm.subscription = sm.chain.SubscribeWithCancel(sm.handleBlockchainNotification)

	return &sm, nil
}
