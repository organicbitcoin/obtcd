//go:build rpctest

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestWalletSyncOBTCNode(t *testing.T) {
	h, err := rpctest.New(&chaincfg.ObtcRegTestParams, nil, []string{"--expiryindex"}, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.TearDown()) })
	require.NoError(t, h.SetUp(false, 0))

	s, err := newSimulatorWithClient(h.Client, filepath.Join(t.TempDir(), "state.json"),
		"snapshot", h.ActiveNet, false)
	require.NoError(t, err)
	defer s.close()
	check := func(height int32, count int) {
		t.Helper()
		require.NoError(t, s.syncChain())
		require.Equal(t, height, s.wallet.currentHeight)
		require.Equal(t, count, s.wallet.totalConfirmedCount())
		require.Zero(t, s.wallet.spendableBalance(), "coinbase must still be immature")
	}
	check(0, 0)
	address, err := s.wallet.km.miningAddress()
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(address)
	require.NoError(t, err)
	block, err := h.GenerateAndSubmitBlockWithCustomCoinbaseOutputs(nil, -1,
		time.Time{}, []wire.TxOut{{Value: 100000, PkScript: script}})
	require.NoError(t, err)
	check(1, 1)
	require.NoError(t, h.Client.InvalidateBlock(block.Hash()))
	check(0, 0)
	require.NoError(t, h.Client.ReconsiderBlock(block.Hash()))
	check(1, 1)
}

// The harness pays its own coinbase. A simulator expecting a different
// mining address must stop instead of continually generating more blocks.
func TestFundingMaturityWindow(t *testing.T) {
	h, err := rpctest.New(&chaincfg.ObtcRegTestParams, nil, nil, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.TearDown()) })
	require.NoError(t, h.SetUp(false, 0))
	s, err := newSimulatorWithClient(h.Client, filepath.Join(t.TempDir(), "state.json"),
		"funding", h.ActiveNet, false)
	require.NoError(t, err)
	defer s.close()

	require.ErrorContains(t, s.prepareUTXOs(1, 10000, 1, 1), "mining address")
	require.Equal(t, int32(h.ActiveNet.CoinbaseMaturity)+1, s.wallet.currentHeight)
	require.Zero(t, s.wallet.spendableBalance())

	// A reward to this wallet can be immature when funding starts.
	address, err := s.wallet.km.miningAddress()
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(address)
	require.NoError(t, err)
	_, err = h.GenerateAndSubmitBlockWithCustomCoinbaseOutputs(nil, -1, time.Time{},
		[]wire.TxOut{{Value: 100000, PkScript: script}})
	require.NoError(t, err)
	require.NoError(t, s.syncChain())
	require.Zero(t, s.wallet.spendableBalance())
	before := s.wallet.currentHeight
	require.NoError(t, s.prepareUTXOs(1, 10000, 1, 1))
	require.Equal(t, before+int32(h.ActiveNet.CoinbaseMaturity), s.wallet.currentHeight,
		"no confirmation block is needed when maturity alone meets the target")
	require.EqualValues(t, 100000, s.wallet.spendableBalance())
	before = s.wallet.currentHeight
	require.NoError(t, s.prepareUTXOs(1, 10000, 1, 1))
	require.Equal(t, before, s.wallet.currentHeight)

	// A separate test wallet starts with no outputs. It should see the
	// requested amount in the next block and no residual pending spends.
	recipient := newTestWalletWithNet(t, h.ActiveNet)
	require.NoError(t, s.prepareWalletUTXOs(1, 10000, 10, 1, recipient))
	require.Equal(t, before+1, recipient.currentHeight)
	require.EqualValues(t, 10000, recipient.spendableBalance())
	require.Equal(t, 1, recipient.spendableCount())
	require.Empty(t, recipient.pendingSpends)
	require.EqualValues(t, 2, recipient.km.nextIndex)

	path := filepath.Join(t.TempDir(), "recipient.json")
	require.NoError(t, recipient.km.save(path))
	reopened, err := newSimulatorWithClient(h.Client, path, "primary", h.ActiveNet, false)
	require.NoError(t, err)
	require.NoError(t, reopened.syncChain())
	require.Equal(t, recipient.spendableBalance(), reopened.wallet.spendableBalance())
	reopened.close()
	// The RPC connection belongs to the harness.
	height, err := h.Client.GetBlockCount()
	require.NoError(t, err)
	require.EqualValues(t, recipient.currentHeight, height)
}
