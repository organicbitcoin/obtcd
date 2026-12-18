// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// syncBlocks produces a short, deterministic chain with valid proof of
// work, starting just above the supplied simulation network genesis.
func syncBlocks(t *testing.T, params *chaincfg.Params, count int) []*btcutil.Block {
	t.Helper()
	blocks := make([]*btcutil.Block, count)
	prev := *params.GenesisHash
	target := blockchain.CompactToBig(params.PowLimitBits)
	for i := range blocks {
		height := int32(i + 1)
		sig, err := txscript.NewScriptBuilder().AddInt64(int64(height)).AddInt64(0).Script()
		require.NoError(t, err)
		tx := wire.NewMsgTx(1)
		tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&zeroHash, wire.MaxPrevOutIndex), sig, nil))
		tx.AddTxOut(wire.NewTxOut(blockchain.CalcBlockSubsidy(height, params), []byte{txscript.OP_TRUE}))
		msg := wire.NewMsgBlock(&wire.BlockHeader{
			Version: 4, PrevBlock: prev, MerkleRoot: tx.TxHash(),
			Timestamp: params.GenesisBlock.Header.Timestamp.Add(time.Duration(height) * time.Minute),
			Bits:      params.PowLimitBits,
		})
		require.NoError(t, msg.AddTransaction(tx))
		for {
			hash := msg.BlockHash()
			if blockchain.HashToBig(&hash).Cmp(target) <= 0 {
				prev = hash
				break
			}
			msg.Header.Nonce++
		}
		blocks[i] = btcutil.NewBlock(msg)
	}
	return blocks
}

func connectSyncBlock(t *testing.T, sm *SyncManager, b *btcutil.Block) {
	t.Helper()
	main, orphan, err := sm.chain.ProcessBlock(b, blockchain.BFNone)
	require.NoError(t, err)
	require.True(t, main)
	require.False(t, orphan)
}

func TestSyncCandidateRangeChanges(t *testing.T) {
	const limited = wire.SFNodeNetworkLimited | wire.SFNodeWitness
	const window = wire.NodeNetworkLimitedBlockThreshold
	for _, tc := range []struct {
		name           string
		services       wire.ServiceFlag
		initial, later int32
		advance, want  bool
	}{
		{"exact-window", limited, window, window, false, true},
		{"outside-window", limited, window + 1, window + 1, false, false},
		{"local-catches-up", limited, window + 1, window + 1, true, true},
		{"remote-pulls-ahead", limited, window, window + 1, false, false},
		{"full-and-limited", limited | wire.SFNodeNetwork, window + 1, window + 2, false, true},
		{"no-block-service", wire.SFNodeWitness, 2, 3, false, false},
		{"behind", syncServices, 0, 0, true, false},
		{"equal", syncServices, 0, 1, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := newTestSyncManager(t, &chaincfg.SimNetParams)
			active, _ := createConnectedSyncPeer(t, sm.chainParams, 5, syncServices, "127.0.0.1:18579")
			backup, _ := createConnectedSyncPeer(t, sm.chainParams, tc.initial, tc.services, "127.0.0.1:18580")
			sm.handleNewPeerMsg(active)
			sm.handleNewPeerMsg(backup)
			require.Same(t, active, sm.syncPeer.Load())
			if tc.advance {
				connectSyncBlock(t, sm, syncBlocks(t, sm.chainParams, 1)[0])
			}
			backup.UpdateLastBlockHeight(tc.later)
			sm.handleDonePeerMsg(active)
			if tc.want {
				require.Same(t, backup, sm.syncPeer.Load())
			} else {
				require.Nil(t, sm.syncPeer.Load())
			}
		})
	}
}

func TestSyncReconsidersPeersAfterCatchUp(t *testing.T) {
	for _, trigger := range []string{"failover", "periodic-check"} {
		t.Run(trigger, func(t *testing.T) {
			sm := newTestSyncManager(t, &chaincfg.SimNetParams)
			connectSyncBlock(t, sm, syncBlocks(t, sm.chainParams, 1)[0])
			backup, _ := createConnectedSyncPeer(t, sm.chainParams, 0, syncServices, "127.0.0.1:18581")
			sm.handleNewPeerMsg(backup)
			require.Nil(t, sm.syncPeer.Load())
			if trigger == "failover" {
				active, _ := createConnectedSyncPeer(t, sm.chainParams, 4, syncServices, "127.0.0.1:18582")
				sm.handleNewPeerMsg(active)
				require.Same(t, active, sm.syncPeer.Load())
				backup.UpdateLastBlockHeight(3)
				sm.handleDonePeerMsg(active)
			} else {
				backup.UpdateLastBlockHeight(3)
				sm.handleStallSample()
			}
			require.Same(t, backup, sm.syncPeer.Load())
		})
	}
}

func TestDuplicatePeerNoticeKeepsRequests(t *testing.T) {
	sm := newTestSyncManager(t, &chaincfg.SimNetParams)
	p, _ := createConnectedSyncPeer(t, sm.chainParams, 1, syncServices, "127.0.0.1:18583")
	sm.handleNewPeerMsg(p)
	iv := wire.InvVect{Type: wire.InvTypeBlock, Hash: chainhash.Hash{1}}
	announceInventory(t, sm, p, iv)
	sm.handleNewPeerMsg(p)
	require.Contains(t, sm.peerStates[p].requestedBlocks, iv.Hash)
	sm.handleDonePeerMsg(p)
	require.Empty(t, sm.requestedBlocks)
	require.Nil(t, sm.syncPeer.Load())
}

func TestSyncServiceRequirements(t *testing.T) {
	for _, tc := range []struct {
		name     string
		params   *chaincfg.Params
		services wire.ServiceFlag
		addr     string
		want     bool
	}{
		{"regression-local", &chaincfg.RegressionNetParams, wire.SFNodeWitness, "127.0.0.1:18584", true},
		{"regression-other", &chaincfg.RegressionNetParams, syncServices, "192.0.2.1:18584", false},
		{"obtc-local", &chaincfg.ObtcRegTestParams, wire.SFNodeWitness, "127.0.0.1:18584", false},
		{"obtc-full", &chaincfg.ObtcRegTestParams, syncServices, "127.0.0.1:18584", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := newTestSyncManager(t, tc.params)
			// Only the configured peer address varies. The test
			// transport always connects over local loopback.
			p, _ := createConnectedSyncPeer(t, tc.params, 2, tc.services, tc.addr)
			sm.handleNewPeerMsg(p)
			require.Equal(t, tc.want, sm.syncPeer.Load() == p)
			require.True(t, p.Connected())
		})
	}
}

func TestStallAtTipKeepsConnection(t *testing.T) {
	params := currentSyncParams()
	sm := newTestSyncManager(t, params)
	p, _ := createConnectedSyncPeer(t, params, 0, syncServices, "127.0.0.1:18585")
	sm.handleNewPeerMsg(p)
	require.Nil(t, sm.syncPeer.Load())
	sm.syncPeer.Store(p)
	sm.lastProgressTime = time.Now()
	sm.handleStallSample()
	require.Same(t, p, sm.syncPeer.Load())
	sm.lastProgressTime = time.Now().Add(-maxStallDuration - time.Second)
	sm.handleStallSample()
	require.Nil(t, sm.syncPeer.Load())
	require.True(t, p.Connected())
	require.Contains(t, sm.peerStates, p)
	require.True(t, sm.current())
}

// A peer that has served its entire advertised range can remain
// connected while a second route to a higher chain becomes available.
func TestSyncContinuesWithHigherPeer(t *testing.T) {
	for _, tc := range []struct {
		name         string
		early, local bool
		height       int32
		services     wire.ServiceFlag
		switchPeer   bool
	}{
		{"higher-arrives-after", false, false, 6, syncServices, true},
		{"higher-waits-during-download", true, false, 6, syncServices, true},
		{"local-finishes-download", true, true, 6, syncServices, true},
		{"equal", false, false, 1, syncServices, false},
		{"behind", false, false, 0, syncServices, false},
		{"outside-service-range", false, false, wire.NodeNetworkLimitedBlockThreshold + 2,
			wire.SFNodeNetworkLimited | wire.SFNodeWitness, false},
		{"no-block-service", false, false, 6, wire.SFNodeWitness, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm, blocks := checkpointManager(t, false)
			old, first := observeSyncPeer(t, sm.chainParams, 1, syncServices)
			next, second := observeSyncPeer(t, sm.chainParams, tc.height, tc.services)
			sm.Start()
			sm.NewPeer(old)
			require.Equal(t, old.ID(), sm.SyncPeerID())
			require.Equal(t, sm.chainParams.GenesisHash, nextRequest(t, first.blocks).BlockLocatorHashes[0])
			if tc.early {
				sm.NewPeer(next)
				require.Equal(t, old.ID(), sm.SyncPeerID(), "do not interrupt a download")
			}
			if tc.local {
				orphan, err := sm.ProcessBlock(blocks[0], blockchain.BFNone)
				require.NoError(t, err)
				require.False(t, orphan)
			} else {
				msg := wire.NewMsgInv()
				require.NoError(t, msg.AddInvVect(wire.NewInvVect(wire.InvTypeBlock, blocks[0].Hash())))
				sm.QueueInv(msg, old)
				requireBlockRequests(t, first, blocks[0])
				done := make(chan struct{}, 1)
				sm.QueueBlock(blocks[0], old, done)
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Fatal("block not processed")
				}
			}
			require.Equal(t, int32(1), sm.chain.BestSnapshot().Height)
			if !tc.early {
				sm.NewPeer(next)
			}
			if tc.switchPeer {
				require.Equal(t, next.ID(), sm.SyncPeerID())
				req := nextRequest(t, second.blocks)
				require.Equal(t, blocks[0].Hash(), req.BlockLocatorHashes[0])
				require.Equal(t, zeroHash, req.HashStop)
			} else {
				require.Equal(t, old.ID(), sm.SyncPeerID())
			}
			require.True(t, old.Connected())
		})
	}
}

// After an unsuccessful handoff the previous peer can have more blocks
// even though our locator is unchanged. An announcement may have arrived
// while that peer was not selected.
func TestReselectPeerAtUnchangedTip(t *testing.T) {
	for _, event := range []string{"disconnect", "stall"} {
		t.Run(event, func(t *testing.T) {
			sm, blocks := checkpointManager(t, false)
			old, a := observeSyncPeer(t, sm.chainParams, 0, syncServices)
			next, b := observeSyncPeer(t, sm.chainParams, 2, syncServices)
			sm.handleNewPeerMsg(old)
			require.Same(t, old, sm.syncPeer.Load())
			first := nextRequest(t, a.blocks)
			sm.handleNewPeerMsg(next)
			require.Same(t, next, sm.syncPeer.Load())
			require.Equal(t, first, nextRequest(t, b.blocks))
			announceInventory(t, sm, old, wire.InvVect{Type: wire.InvTypeBlock, Hash: *blocks[0].Hash()})
			require.Empty(t, sm.requestedBlocks)
			if event == "stall" {
				sm.lastProgressTime = time.Now().Add(-maxStallDuration - time.Second)
				sm.handleStallSample()
			}
			sm.handleDonePeerMsg(next)
			require.Same(t, old, sm.syncPeer.Load())
			require.True(t, old.Connected())
			require.Equal(t, first, nextRequest(t, a.blocks))
			announceInventory(t, sm, old, wire.InvVect{Type: wire.InvTypeBlock, Hash: *blocks[0].Hash()})
			requireBlockRequests(t, a, blocks[0])
			sm.handleBlockMsg(&blockMsg{peer: old, block: blocks[0]})
			require.Equal(t, *blocks[0].Hash(), sm.chain.BestSnapshot().Hash)
		})
	}
}
