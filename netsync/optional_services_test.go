// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// An embedded manager can synchronize blocks without providing a pool,
// or maintain a local pool without forwarding announcements to peers.
func TestSyncManagerOptionalServices(t *testing.T) {
	params := currentSyncParams()
	for _, name := range []string{"chain only", "with pool", "with notifier", "catching up"} {
		t.Run(name, func(t *testing.T) {
			p := params
			if name == "catching up" {
				p = &chaincfg.ObtcRegTestParams
			}
			config := &Config{Chain: createNetsyncTestChain(t, p)}
			funding := reorgSpend(wire.OutPoint{Index: 1}, 50_000)
			op := wire.OutPoint{Hash: *funding.Hash()}
			tx := reorgSpend(op, 40_000)
			if name == "with pool" {
				source := &SyncManager{chainParams: p}
				confirmed, _ := newReorgPool(source, func() int32 { return 1 })
				confirmed[op] = funding
				config.TxMemPool = source.txMemPool
			}
			n := &recordingNotifier{headerNotifier: &headerNotifier{&reorgNotifier{}}}
			if name == "with notifier" {
				config.PeerNotifier = n
			}
			sm, err := New(config)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sm.Stop()) })
			require.Equal(t, name != "catching up", sm.current())
			msg := wire.NewMsgBlock(&wire.BlockHeader{})
			require.NoError(t, msg.AddTransaction(p.GenesisBlock.Transactions[0]))
			require.NoError(t, msg.AddTransaction(tx.MsgTx()))
			block := btcutil.NewBlock(msg)
			notify := func(kind blockchain.NotificationType) {
				t.Helper()
				sm.handleBlockchainNotification(&blockchain.Notification{Type: kind, Data: block})
			}
			t.Run("relay", func(t *testing.T) {
				require.NotPanics(t, func() { notify(blockchain.NTBlockAccepted) })
				if config.PeerNotifier != nil {
					require.Len(t, n.hashes, 1)
					require.Equal(t, *block.Hash(), n.hashes[0])
				}
			})
			t.Run("inventory", func(t *testing.T) {
				for _, kind := range []wire.InvType{wire.InvTypeTx, wire.InvTypeWitnessTx} {
					require.NotPanics(t, func() {
						skip, err := sm.haveInventory(wire.NewInvVect(kind, tx.Hash()))
						require.NoError(t, err)
						require.Equal(t, config.TxMemPool == nil, skip)
					})
				}
			})
			t.Run("received transaction", func(t *testing.T) {
				remote := peer.NewInboundPeer(&peer.Config{ChainParams: p})
				defer remote.Disconnect()
				state := newPeerSyncState()
				sm.peerStates[remote] = state
				defer delete(sm.peerStates, remote)
				require.NotPanics(t, func() { sm.handleTxMsg(&txMsg{tx: tx, peer: remote}) })
				if config.TxMemPool != nil {
					require.True(t, config.TxMemPool.IsTransactionInPool(tx.Hash()))
				}
			})
			t.Run("connect", func(t *testing.T) {
				require.NotPanics(t, func() { notify(blockchain.NTBlockConnected) })
				if config.TxMemPool != nil {
					require.False(t, config.TxMemPool.HaveTransaction(tx.Hash()))
				}
				if config.PeerNotifier != nil {
					require.Equal(t, 1, n.confirmed)
				}
			})
			t.Run("disconnect", func(t *testing.T) {
				require.NotPanics(t, func() { notify(blockchain.NTBlockDisconnected) })
				if config.TxMemPool != nil {
					require.True(t, config.TxMemPool.IsTransactionInPool(tx.Hash()))
				}
			})
		})
	}
}

// With no local pool, a mixed announcement must still fetch the block.
func TestSyncBlocksWithoutPool(t *testing.T) {
	params := currentSyncParams()
	chain := createNetsyncTestChain(t, params)
	remote, requests := observeSyncPeer(t, params, 0, syncServices)
	sm, err := New(&Config{Chain: chain})
	require.NoError(t, err)
	sm.Start()
	t.Cleanup(func() { require.NoError(t, sm.Stop()) })
	sm.NewPeer(remote)
	require.True(t, sm.IsCurrent())

	block := syncBlocks(t, params, 1)[0]
	inv := wire.NewMsgInv()
	tx := reorgSpend(wire.OutPoint{Index: 1}, 50_000)
	for _, kind := range []wire.InvType{wire.InvTypeTx, wire.InvTypeWitnessTx} {
		require.NoError(t, inv.AddInvVect(wire.NewInvVect(kind, tx.Hash())))
	}
	require.NoError(t, inv.AddInvVect(wire.NewInvVect(wire.InvTypeBlock, block.Hash())))
	sm.QueueInv(inv, remote)
	require.Equal(t, []*wire.InvVect{wire.NewInvVect(wire.InvTypeWitnessBlock, block.Hash())}, nextRequest(t, requests.data).InvList)
	done := make(chan struct{}, 2)
	sm.QueueTx(tx, remote, done)
	sm.QueueBlock(block, remote, done)
	for range 2 {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("transaction or block not acknowledged")
		}
	}
	require.NoError(t, sm.Stop())
	require.Equal(t, *block.Hash(), chain.BestSnapshot().Hash)
	require.Equal(t, int32(1), remote.LastBlock())
}
