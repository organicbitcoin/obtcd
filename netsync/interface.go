// Copyright (c) 2017 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package netsync

import (
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
)

// PeerNotifier exposes methods to notify peers of status changes to
// transactions, blocks, etc. Currently server (in the main package) implements
// this interface. The manager waits for callbacks during shutdown.
// Implementations must not wait on Stop from inside a callback.
type PeerNotifier interface {
	AnnounceNewTransactions(newTxs []*mempool.TxDesc)

	UpdatePeerHeights(latestBlkHash *chainhash.Hash, latestHeight int32, updateSource *peer.Peer)

	RelayInventory(invVect *wire.InvVect, data interface{})

	TransactionConfirmed(tx *btcutil.Tx)
}

// Config is a configuration struct used to initialize a new SyncManager.
type Config struct {
	PeerNotifier PeerNotifier           // Optional peer updates and announcements.
	Chain        *blockchain.BlockChain // Required.
	TxMemPool    *mempool.TxPool        // Nil skips transaction downloads and pool updates.
	ChainParams  *chaincfg.Params       // Defaults to Chain.ChainParams().

	DisableCheckpoints bool
	MaxPeers           int // 0 (unbuffered) through MaxPeerCount.

	FeeEstimator *mempool.FeeEstimator

	// BeforeFinalFlush optionally stops external chain writers and
	// waits for their pending updates. It runs on the block handler
	// during shutdown and must not wait on the sync manager.
	BeforeFinalFlush func()
}
