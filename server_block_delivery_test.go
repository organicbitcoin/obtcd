// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Produce a block with the node's normal regtest generator in a private
// database. All listeners and DNS discovery are disabled on both nodes.
func generatePeerBlock(t *testing.T) *wire.MsgBlock {
	t.Helper()
	db := startupDB(t)
	address, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), activeNetParams.Params)
	require.NoError(t, err)
	cfg.miningAddrs = []btcutil.Address{address}
	s := startHandoffServer(t, db)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hashes, err := s.cpuMiner.GenerateNBlocksWithCancel(1, ctx.Done())
	require.NoError(t, err)
	require.Len(t, hashes, 1)
	block, err := s.chain.BlockByHeight(1)
	require.NoError(t, err)
	require.Equal(t, hashes[0], block.Hash())
	result := block.MsgBlock().Copy()
	require.NoError(t, s.Stop())
	s.WaitForShutdown()
	return result
}

// The receiver requests the exact advertised block, accepts the wire
// payload and persists it through a complete database close and reopen.
func TestRequestedPeerBlockRestart(t *testing.T) {
	block := generatePeerBlock(t)
	hash := block.BlockHash()

	// Switch to an empty directory only after the source has stopped.
	cfg = &config{DataDir: t.TempDir(), ObtcRegTest: true, DisableDNSSeed: true,
		MaxPeers: 2, TrickleInterval: time.Second, UtxoCacheMaxSizeMiB: 8}
	path := filepath.Join(cfg.DataDir, "chain")
	db, err := database.Create("ffldb", path, activeNetParams.Net)
	require.NoError(t, err)
	closeDB := sync.OnceFunc(func() { require.NoError(t, db.Close()) })
	t.Cleanup(closeDB)
	s := startHandoffServer(t, db)
	require.Zero(t, s.chain.BestSnapshot().Height)
	c := openPeerServicePipe(t, s, false, wire.SFNodeNetwork|wire.SFNodeWitness, 1)
	first := c.read(t)
	require.IsType(t, &wire.MsgGetBlocks{}, first)
	require.Equal(t, []*chainhash.Hash{s.chainParams.GenesisHash}, first.(*wire.MsgGetBlocks).BlockLocatorHashes)
	sp := c.livePeer(t)
	require.Equal(t, sp.ID(), s.syncManager.SyncPeerID())
	inv := wire.NewMsgInv()
	require.NoError(t, inv.AddInvVect(wire.NewInvVect(wire.InvTypeBlock, &hash)))
	c.write(t, inv)
	request := c.read(t)
	require.IsType(t, &wire.MsgGetData{}, request)
	require.Equal(t, []*wire.InvVect{wire.NewInvVect(wire.InvTypeWitnessBlock, &hash)}, request.(*wire.MsgGetData).InvList)
	c.write(t, block)
	c.ping(t, 17)
	require.Equal(t, hash, s.chain.BestSnapshot().Hash)
	require.Equal(t, int32(1), sp.LastBlock())
	require.NoError(t, s.Stop())
	s.WaitForShutdown()
	c.waitClosed(t)
	closeDB()

	reopened, err := database.Open("ffldb", path, activeNetParams.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	restarted := startHandoffServer(t, reopened)
	require.Equal(t, int32(1), restarted.chain.BestSnapshot().Height)
	read, err := restarted.chain.BlockByHeight(1)
	require.NoError(t, err)
	require.Equal(t, hash, *read.Hash())
	got, err := read.Bytes()
	require.NoError(t, err)
	var want bytes.Buffer
	require.NoError(t, block.Serialize(&want))
	require.Equal(t, want.Bytes(), got)
}
