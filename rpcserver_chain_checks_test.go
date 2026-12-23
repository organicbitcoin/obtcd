// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestVerifyChainLevelAndDepth(t *testing.T) {
	s := newPreviewRPC(t, 0, 0)
	verify := func(level, depth int32, want bool) {
		t.Helper()
		got, err := handleVerifyChain(s, btcjson.NewVerifyChainCmd(&level, &depth), nil)
		require.NoError(t, err)
		require.Equal(t, want, got, "level %d, depth %d", level, depth)
	}
	// With only the genesis anchor there is nothing to read or validate.
	verify(1, 0, true)
	verify(0, math.MaxInt32, true)

	// Choose the proof result explicitly. A random regtest nonce would
	// cause the level-one sanity check to pass only part of the time.
	for _, valid := range []bool{false, true} {
		tmpl, err := s.cfg.Generator.NewBlockTemplate(nil)
		require.NoError(t, err)
		target := blockchain.CompactToBig(tmpl.Block.Header.Bits)
		for {
			hash := tmpl.Block.BlockHash()
			if (blockchain.HashToBig(&hash).Cmp(target) <= 0) == valid {
				break
			}
			tmpl.Block.Header.Nonce++
			require.Less(t, tmpl.Block.Header.Nonce, uint32(1000))
		}
		// The regtest fixture deliberately admits the first block without
		// checking proof of work. Its identity and linkage are still valid.
		processExpiryBlock(t, s, tmpl.Block, true)
	}
	verify(0, 0, true)
	verify(1, 1, true)
	verify(1, 2, false)
	verify(1, 0, false)
	verify(3, math.MaxInt32, false)
	got, err := handleVerifyChain(s, btcjson.NewVerifyChainCmd(nil, nil), nil)
	require.NoError(t, err)
	require.Equal(t, false, got)
}

// Stop the request immediately after a successful read. This makes
// mid-verification cancellation independent of the speed of the database.
type interruptVerifyDB struct {
	database.DB
	stop func()
}

func (db *interruptVerifyDB) View(fn func(database.Tx) error) error {
	err := db.DB.View(fn)
	if db.stop != nil {
		db.stop()
		db.stop = nil
	}
	return err
}

func TestVerifyChainDefaultWindow(t *testing.T) {
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "depth"), chaincfg.ObtcRegTestParams.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	tracked := &verifyReadDB{DB: db}
	stopping := &interruptVerifyDB{DB: tracked}
	s := newPreviewOnDB(t, stopping, 289, 0)
	first, err := s.cfg.Chain.BlockHashByHeight(1)
	require.NoError(t, err)
	second, err := s.cfg.Chain.BlockHashByHeight(2)
	require.NoError(t, err)
	tracked.fail = first
	tracked.read = nil
	zero := int32(0)
	// The omitted depth checks exactly 288 non-genesis blocks.
	got, err := handleVerifyChain(s, btcjson.NewVerifyChainCmd(&zero, nil), nil)
	require.NoError(t, err)
	require.Equal(t, true, got)
	require.Len(t, tracked.read, 288)
	require.Equal(t, s.cfg.Chain.BestSnapshot().Hash, tracked.read[0])
	require.Equal(t, *second, tracked.read[287])
	for _, depth := range []int32{0, 289, math.MaxInt32} {
		tracked.read = nil
		got, err = handleVerifyChain(s, btcjson.NewVerifyChainCmd(&zero, &depth), nil)
		require.NoError(t, err)
		require.Equal(t, false, got)
		require.Len(t, tracked.read, 289)
		require.Equal(t, *first, tracked.read[288])
	}
	tracked.read = nil
	quit := make(chan struct{})
	stopping.stop = func() { close(quit) }
	_, err = handleVerifyChain(s, btcjson.NewVerifyChainCmd(&zero, &zero), quit)
	require.ErrorIs(t, err, ErrClientQuit)
	require.Len(t, tracked.read, 1)
	require.Equal(t, s.cfg.Chain.BestSnapshot().Hash, tracked.read[0])

	tracked.read = nil
	s.quit = make(chan int)
	close(s.quit)
	_, err = handleVerifyChain(s, btcjson.NewVerifyChainCmd(&zero, &zero), nil)
	require.ErrorIs(t, err, ErrClientQuit)
	require.Empty(t, tracked.read)
}

func TestNetworkHashPSClockSkew(t *testing.T) {
	s := newPreviewRPC(t, 0, 0)
	rate := func(blocks, height int) float64 {
		t.Helper()
		got, err := handleGetNetworkHashPS(s, btcjson.NewGetNetworkHashPSCmd(&blocks, &height), nil)
		require.NoError(t, err)
		return got.(float64)
	}
	require.Zero(t, rate(1, -1))
	genesis := s.cfg.ChainParams.GenesisBlock.Header.Timestamp
	// Legal timestamps need not be strictly increasing. The maximum in
	// the first three blocks is neither endpoint of the two-block window.
	var work float64
	for _, delta := range []int{100, 200, 150, 200, 200} {
		tmpl, err := s.cfg.Generator.NewBlockTemplate(nil)
		require.NoError(t, err)
		tmpl.Block.Header.Timestamp = genesis.Add(time.Duration(delta) * time.Second)
		processExpiryBlock(t, s, tmpl.Block, true)
		w, _ := blockchain.CalcWork(tmpl.Block.Header.Bits).Float64()
		if work == 0 {
			work = w
		}
		require.Equal(t, work, w)
	}
	require.Positive(t, work)
	require.Equal(t, 2*work/100, rate(2, 3))
	require.Equal(t, work/50, rate(1, 3))
	require.Zero(t, rate(1, -1))
	require.Equal(t, 2*work/50, rate(2, -1))
	require.Equal(t, 5*work/200, rate(0, -1))
}

func TestNetworkHashPSShutdown(t *testing.T) {
	s := newGenerationRPC(t, nil)
	_, err := handleGenerate(s, btcjson.NewGenerateCmd(3), nil)
	require.NoError(t, err)
	stop := make(chan int)
	s.quit = stop
	close(stop)
	got, err := handleGetNetworkHashPS(s, btcjson.NewGetNetworkHashPSCmd(nil, nil), nil)
	require.ErrorIs(t, err, ErrClientQuit)
	require.Nil(t, got)
	got, err = handleGetMiningInfo(s, nil, nil)
	require.ErrorIs(t, err, ErrClientQuit)
	require.Nil(t, got)
}

func TestMiningInfoRateAcrossReorg(t *testing.T) {
	s := newGenerationRPC(t, nil)
	_, err := handleGenerate(s, btcjson.NewGenerateCmd(3), nil)
	require.NoError(t, err)
	chain := s.cfg.Chain
	before := chain.BestSnapshot()
	check := func(best *blockchain.BestState) float64 {
		t.Helper()
		got, err := handleGetMiningInfo(s, nil, nil)
		require.NoError(t, err)
		info := got.(*btcjson.GetMiningInfoResult)
		require.EqualValues(t, best.Height, info.Blocks)
		require.Equal(t, best.BlockSize, info.CurrentBlockSize)
		require.Equal(t, best.BlockWeight, info.CurrentBlockWeight)
		rate, err := handleGetNetworkHashPS(s, btcjson.NewGetNetworkHashPSCmd(nil, nil), nil)
		require.NoError(t, err)
		require.Equal(t, rate, info.NetworkHashPS)
		return info.NetworkHashPS
	}
	oldRate := check(before)
	require.NoError(t, chain.InvalidateBlock(&before.Hash))
	require.NotEqual(t, oldRate, check(chain.BestSnapshot()))
	pinned, err := s.networkHashPS(before, btcjson.NewGetNetworkHashPSCmd(nil, nil), nil)
	require.NoError(t, err)
	require.Equal(t, oldRate, pinned)
	require.NoError(t, chain.ReconsiderBlock(&before.Hash))
	require.Equal(t, oldRate, check(chain.BestSnapshot()))
}
