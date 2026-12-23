// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Inject one or more failed membership checks for a particular header.
// Chain construction, header linkage and all other DB operations are real.
type headerReadDB struct {
	database.DB
	hash           chainhash.Hash
	remaining      int
	failure        error
	nextRead       error
	failAfterStore *chainhash.Hash
}

func (db *headerReadDB) Update(fn func(database.Tx) error) error {
	return db.DB.Update(func(tx database.Tx) error {
		if db.failAfterStore != nil {
			stored, err := tx.HasBlock(db.failAfterStore)
			if err != nil {
				return err
			}
			if stored {
				db.failAfterStore = nil
				return errors.New("temporary chain write failure")
			}
		}
		return fn(tx)
	})
}

type headerReadTx struct {
	database.Tx
	db *headerReadDB
}

func (db *headerReadDB) View(fn func(database.Tx) error) error {
	if err := db.nextRead; err != nil {
		db.nextRead = nil
		return err
	}
	return db.DB.View(func(tx database.Tx) error { return fn(&headerReadTx{tx, db}) })
}

func (tx *headerReadTx) HasBlock(hash *chainhash.Hash) (bool, error) {
	if tx.db.remaining > 0 && tx.db.hash == *hash {
		tx.db.remaining--
		if tx.db.failure != nil {
			return false, tx.db.failure
		}
		return false, errors.New("temporary block index read failure")
	}
	return tx.Tx.HasBlock(hash)
}

func headerLookupManager(t *testing.T) (*SyncManager, *headerReadDB, []*btcutil.Block) {
	t.Helper()
	return headerLookupWithParams(t, &chaincfg.ObtcRegTestParams)
}

func headerLookupWithParams(t *testing.T, params *chaincfg.Params) (*SyncManager, *headerReadDB, []*btcutil.Block) {
	t.Helper()
	blocks := syncBlocks(t, params, 3)
	store, err := database.Create("ffldb", filepath.Join(t.TempDir(), "blocks"), params.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	db := &headerReadDB{DB: store}
	chain := testChainWithDB(t, db, params, chaincfg.Checkpoint{Height: 3, Hash: blocks[2].Hash()})
	sm, err := New(&Config{Chain: chain, ChainParams: params, MaxPeers: 2})
	require.NoError(t, err)
	t.Cleanup(func() { require.ErrorIs(t, sm.Stop(), db.failure) })
	_, notifier := newReorgPool(sm, func() int32 { return chain.BestSnapshot().Height })
	sm.peerNotifier = &headerNotifier{notifier}
	return sm, db, blocks
}

func TestHeaderLookupStorageFailure(t *testing.T) {
	sm, db, blocks := headerLookupManager(t)
	p, r := observeSyncPeer(t, sm.chainParams, 3, syncServices)
	sm.handleNewPeerMsg(p)
	requireHeaderRequest(t, r, sm.chainParams.GenesisHash, blocks[2].Hash())
	db.hash, db.remaining = *blocks[0].Hash(), 1
	db.failure = database.Error{ErrorCode: database.ErrCorruption, Description: "missing block index"}
	msg := wire.NewMsgHeaders()
	for _, block := range blocks {
		require.NoError(t, msg.AddBlockHeader(&block.MsgBlock().Header))
	}
	sm.Start()
	sm.QueueHeaders(msg, p)
	select {
	case <-sm.StorageFailed():
	case <-time.After(5 * time.Second):
		t.Fatal("index failure did not interrupt the header download")
	}
	require.ErrorIs(t, sm.Stop(), db.failure)
	require.Empty(t, r.rejects)
	require.Empty(t, r.data)
	require.Zero(t, sm.chain.BestSnapshot().Height)
}

func TestHeaderLookupRecovery(t *testing.T) {
	for _, first := range []bool{true, false} {
		name, index := "mid-batch", 1
		if first {
			name, index = "first", 0
		}
		t.Run(name, func(t *testing.T) {
			sm, db, blocks := headerLookupManager(t)
			params, chain := sm.chainParams, sm.chain
			p, r := observeSyncPeer(t, params, 3, syncServices)
			sm.handleNewPeerMsg(p)
			requireHeaderRequest(t, r, params.GenesisHash, blocks[2].Hash())
			db.hash, db.remaining = *blocks[index].Hash(), 2
			sendSyncHeaders(t, sm, p, blocks...)
			require.Equal(t, 1, db.remaining)
			require.Len(t, sm.requestedBlocks, index)
			if index > 0 {
				requireBlockRequests(t, r, blocks[:index]...)
			}
			require.NotNil(t, sm.startHeader)
			require.Equal(t, &db.hash, sm.startHeader.Value.(*headerNode).hash)
			// A repeated local failure should not penalize the peer.
			sm.lastProgressTime = time.Now().Add(-maxStallDuration - time.Second)
			sm.handleStallSample()
			require.Zero(t, db.remaining)
			require.True(t, p.Connected())
			require.Len(t, sm.requestedBlocks, index)
			sm.handleStallSample()
			requireBlockRequests(t, r, blocks[index:]...)
			require.Len(t, sm.requestedBlocks, len(blocks))
			require.Nil(t, sm.startHeader)
			sm.handleStallSample()
			require.True(t, p.Connected())
			for _, block := range blocks {
				sm.handleBlockMsg(&blockMsg{peer: p, block: block})
			}
			require.Equal(t, *blocks[2].Hash(), chain.BestSnapshot().Hash)
			require.Empty(t, sm.requestedBlocks)
			require.Equal(t, syncByInv, sm.phase)
		})
	}
}

func TestHeaderLookupMissingResponse(t *testing.T) {
	sm, db, blocks := headerLookupManager(t)
	p, r := observeSyncPeer(t, sm.chainParams, 3, syncServices)
	sm.handleNewPeerMsg(p)
	requireHeaderRequest(t, r, sm.chainParams.GenesisHash, blocks[2].Hash())
	sendSyncHeaders(t, sm, p, blocks...)
	requireBlockRequests(t, r, blocks...)
	db.hash, db.remaining = *blocks[0].Hash(), 1
	missingInventory(t, sm, p, wire.InvVect{Type: wire.InvTypeBlock, Hash: db.hash})
	require.Zero(t, db.remaining)
	require.True(t, sm.retryHeaderLookup)
	require.Equal(t, syncHeaderBlocks, sm.phase)
	sm.handleStallSample()
	require.False(t, sm.retryHeaderLookup)
	require.Equal(t, syncByInv, sm.phase)
	req := nextRequest(t, r.blocks)
	require.Equal(t, sm.chainParams.GenesisHash, req.BlockLocatorHashes[0])
	require.Equal(t, zeroHash, req.HashStop)
	require.True(t, p.Connected())
}

func TestHeaderLookupPeerChange(t *testing.T) {
	sm, db, blocks := headerLookupManager(t)
	p, r := observeSyncPeer(t, sm.chainParams, 3, syncServices)
	sm.handleNewPeerMsg(p)
	requireHeaderRequest(t, r, sm.chainParams.GenesisHash, blocks[2].Hash())
	db.hash, db.remaining = *blocks[0].Hash(), 1
	sendSyncHeaders(t, sm, p, blocks...)
	require.True(t, sm.retryHeaderLookup)
	p.Disconnect()
	sm.handleDonePeerMsg(p)
	require.False(t, sm.retryHeaderLookup)
	require.Nil(t, sm.startHeader)
	require.Empty(t, sm.requestedBlocks)
	sm.handleStallSample()
	other, requests := observeSyncPeer(t, sm.chainParams, 3, syncServices)
	sm.handleNewPeerMsg(other)
	requireHeaderRequest(t, requests, sm.chainParams.GenesisHash, blocks[2].Hash())
	sendSyncHeaders(t, sm, other, blocks...)
	requireBlockRequests(t, requests, blocks...)
}

// A successful body write followed by a failed chain update must not leave
// the checkpoint queue waiting forever for a block it no longer requests.
func TestHeaderSyncRetriesStoredCandidate(t *testing.T) {
	sm, db, blocks := headerLookupManager(t)
	p, r := observeSyncPeer(t, sm.chainParams, 3, syncServices)
	sm.handleNewPeerMsg(p)
	requireHeaderRequest(t, r, sm.chainParams.GenesisHash, blocks[2].Hash())
	sendSyncHeaders(t, sm, p, blocks...)
	requireBlockRequests(t, r, blocks...)
	db.failAfterStore = blocks[0].Hash()
	sm.handleBlockMsg(&blockMsg{peer: p, block: blocks[0]})
	require.Nil(t, db.failAfterStore)
	require.Zero(t, sm.chain.BestSnapshot().Height)
	require.Equal(t, syncByInv, sm.phase)
	req := nextRequest(t, r.blocks)
	// The retry request is sent after the handling of the failed write,
	// so it also establishes that earlier messages have been delivered.
	require.Empty(t, r.rejects)
	require.Equal(t, sm.chainParams.GenesisHash, req.BlockLocatorHashes[0])
	// A repeated getblocks request does not guarantee another announcement.
	sm.handleStallSample()
	requireBlockRequests(t, r, blocks[0])
	for _, block := range blocks {
		sm.handleBlockMsg(&blockMsg{peer: p, block: block})
	}
	require.Equal(t, *blocks[2].Hash(), sm.chain.BestSnapshot().Hash)
	require.Empty(t, sm.requestedBlocks)
	require.Empty(t, sm.peerStates[p].requestedBlocks)
	require.True(t, p.Connected())
}

func TestHeaderLookupMissingFatal(t *testing.T) {
	sm, db, blocks := headerLookupManager(t)
	p, r := observeSyncPeer(t, sm.chainParams, 3, syncServices)
	sm.handleNewPeerMsg(p)
	requireHeaderRequest(t, r, sm.chainParams.GenesisHash, blocks[2].Hash())
	sendSyncHeaders(t, sm, p, blocks...)
	requireBlockRequests(t, r, blocks...)
	db.hash, db.remaining = *blocks[0].Hash(), 1
	db.failure = database.Error{ErrorCode: database.ErrCorruption, Description: "missing header index"}
	msg := wire.NewMsgNotFound()
	require.NoError(t, msg.AddInvVect(wire.NewInvVect(wire.InvTypeWitnessBlock, &db.hash)))
	sm.Start()
	sm.QueueNotFound(msg, p)
	select {
	case <-sm.StorageFailed():
	case <-time.After(5 * time.Second):
		t.Fatal("missing failure notification after block lookup")
	}
	require.ErrorIs(t, sm.Stop(), db.failure)
	require.Empty(t, r.rejects)
	require.Empty(t, r.blocks)
	require.Empty(t, r.data)
}

func TestInventoryChildDuringHeaderDownload(t *testing.T) {
	sm, db, blocks := headerLookupWithParams(t, currentSyncParams())
	p, a := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	sm.handleNewPeerMsg(p)
	child := syncBlocks(t, sm.chainParams, 4)[3]
	announceInventory(t, sm, p, wire.InvVect{Type: wire.InvTypeBlock, Hash: *child.Hash()})
	requireBlockRequests(t, a, child)
	source, b := observeSyncPeer(t, sm.chainParams, 3, syncServices)
	sm.handleNewPeerMsg(source)
	requireHeaderRequest(t, b, sm.chainParams.GenesisHash, blocks[2].Hash())
	sendSyncHeaders(t, sm, source, blocks...)
	requireBlockRequests(t, b, blocks...)
	sm.handleBlockMsg(&blockMsg{peer: p, block: child})
	require.True(t, sm.chain.IsKnownOrphan(child.Hash()))
	db.failAfterStore = child.Hash()
	for _, block := range blocks {
		sm.handleBlockMsg(&blockMsg{peer: source, block: block})
	}
	require.Nil(t, db.failAfterStore)
	require.Equal(t, *blocks[2].Hash(), sm.chain.BestSnapshot().Hash)
	require.Equal(t, syncByInv, sm.phase)
	sm.handleStallSample()
	require.Same(t, sm.peerStates[p], sm.requestedBlocks[*child.Hash()].owner)
	requireBlockRequests(t, a, child)
	sm.handleBlockMsg(&blockMsg{peer: p, block: child})
	require.Equal(t, *child.Hash(), sm.chain.BestSnapshot().Hash)
	require.Empty(t, sm.deferred)
	require.Empty(t, sm.orphanSources)
}
