// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/mining/cpuminer"
	"github.com/stretchr/testify/require"
)

// Use real regtest templates and block validation for discrete requests.
// Continuous workers stay offline so no blocks are found in the background.
func newGenerationRPC(t *testing.T, beforeSubmit func() (bool, error)) *rpcServer {
	t.Helper()
	s := newPreviewRPC(t, 0, 0)
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), s.cfg.ChainParams)
	require.NoError(t, err)
	old := cfg
	cfg = &config{ObtcRegTest: true, miningAddrs: []btcutil.Address{addr}}
	t.Cleanup(func() { cfg = old })
	s.cfg.TxMemPool = &mempool.TxPool{}
	s.cfg.CPUMiner = cpuminer.New(&cpuminer.Config{
		ChainParams:            s.cfg.ChainParams,
		BlockTemplateGenerator: s.cfg.Generator,
		MiningAddrs:            cfg.miningAddrs,
		ConnectedCount:         func() int32 { return 0 },
		IsCurrent:              func() bool { return true },
		ProcessBlock: func(block *btcutil.Block, flags blockchain.BehaviorFlags) (bool, error) {
			if beforeSubmit != nil {
				if orphan, err := beforeSubmit(); orphan || err != nil {
					return orphan, err
				}
			}
			_, orphan, err := s.cfg.Chain.ProcessBlock(block, flags)
			return orphan, err
		},
	})
	t.Cleanup(s.cfg.CPUMiner.Stop)
	return s
}

func TestGenerateRPCValidation(t *testing.T) {
	s := newGenerationRPC(t, nil)
	check := func(err error, code btcjson.RPCErrorCode) {
		t.Helper()
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, code, rpcErr.Code)
		require.False(t, s.cfg.CPUMiner.IsMining())
		require.Zero(t, s.cfg.Chain.BestSnapshot().Height)
	}
	_, err := handleGenerate(s, btcjson.NewGenerateCmd(0), nil)
	check(err, btcjson.ErrRPCInternal.Code)

	params := *s.cfg.ChainParams
	params.GenerateSupported = false
	s.cfg.ChainParams = &params
	_, err = handleGenerate(s, btcjson.NewGenerateCmd(1), nil)
	check(err, btcjson.ErrRPCDifficulty)

	cfg.miningAddrs = nil
	_, err = handleGenerate(s, btcjson.NewGenerateCmd(1), nil)
	check(err, btcjson.ErrRPCInternal.Code)
	_, err = handleSetGenerate(s, btcjson.NewSetGenerateCmd(true, nil), nil)
	check(err, btcjson.ErrRPCInternal.Code)
	_, err = handleSetGenerate(s, btcjson.NewSetGenerateCmd(false, nil), nil)
	require.NoError(t, err)
}

func TestGenerateRPCProgress(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cancel   bool
		at       int
		orphan   bool
		failure  error
		accepted int32
	}{
		{name: "success", accepted: 2},
		{name: "already cancelled", cancel: true},
		{name: "cancel during first submission", cancel: true, at: 1, accepted: 1},
		{name: "cancel during last submission", cancel: true, at: 2, accepted: 2},
		{name: "rejected first", at: 1, failure: errors.New("rejected")},
		{name: "rejected second", at: 2, failure: errors.New("rejected"), accepted: 1},
		{name: "orphan second", at: 2, orphan: true, accepted: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quit := make(chan struct{})
			if tc.cancel && tc.at == 0 {
				close(quit)
			}
			calls := 0
			s := newGenerationRPC(t, func() (bool, error) {
				calls++
				if calls == tc.at {
					if tc.cancel {
						close(quit)
					}
					return tc.orphan, tc.failure
				}
				return false, nil
			})
			chain := s.cfg.Chain
			result, err := handleGenerate(s, btcjson.NewGenerateCmd(2), quit)
			require.False(t, s.cfg.CPUMiner.IsMining())
			require.Equal(t, tc.accepted, chain.BestSnapshot().Height)
			switch {
			case tc.accepted == 2:
				require.NoError(t, err)
				hashes := result.([]string)
				require.Len(t, hashes, 2)
				for i, got := range hashes {
					hash, err := chain.BlockHashByHeight(int32(i + 1))
					require.NoError(t, err)
					require.Equal(t, hash.String(), got)
				}
			case tc.cancel:
				require.ErrorIs(t, err, ErrClientQuit)
				require.Nil(t, result)
			default:
				var rpcErr *btcjson.RPCError
				require.ErrorAs(t, err, &rpcErr)
				require.Equal(t, btcjson.ErrRPCInternal.Code, rpcErr.Code)
				require.Contains(t, rpcErr.Message, fmt.Sprintf("Generated %d of 2 blocks", tc.accepted))
				if tc.orphan {
					require.Contains(t, rpcErr.Message, "orphan")
				} else {
					require.Contains(t, rpcErr.Message, tc.failure.Error())
				}
				require.Nil(t, result)
			}
			if tc.cancel {
				require.Equal(t, tc.at, calls)
			}

			// A new request must start at the last accepted block.
			result, err = handleGenerate(s, btcjson.NewGenerateCmd(1), nil)
			require.NoError(t, err)
			best := chain.BestSnapshot()
			require.Equal(t, tc.accepted+1, best.Height)
			require.Equal(t, []string{best.Hash.String()}, result)
		})
	}
}

func TestSetGenerateRPCWorkers(t *testing.T) {
	s := newGenerationRPC(t, nil)
	set := func(on bool, n *int) {
		t.Helper()
		result, err := handleSetGenerate(s, btcjson.NewSetGenerateCmd(on, n), nil)
		require.NoError(t, err)
		require.Nil(t, result)
	}
	check := func(on bool, n int32) {
		t.Helper()
		got, err := handleGetGenerate(s, nil, nil)
		require.NoError(t, err)
		require.Equal(t, on, got)
		got, err = handleGetMiningInfo(s, nil, nil)
		require.NoError(t, err)
		info := got.(*btcjson.GetMiningInfoResult)
		require.Equal(t, on, info.Generate)
		require.Equal(t, n, info.GenProcLimit)
		require.Zero(t, info.Blocks)
		require.Zero(t, info.HashesPerSec)
		got, err = handleGetHashesPerSec(s, nil, nil)
		require.NoError(t, err)
		require.Equal(t, int64(0), got)
	}
	one, two, zero := 1, 2, 0
	set(true, &one)
	check(true, 1)
	_, err := handleGenerate(s, btcjson.NewGenerateCmd(1), nil)
	require.ErrorContains(t, err, "already CPU mining")
	set(true, &two)
	check(true, 2)
	set(true, &zero)
	check(false, 2)
	set(true, nil)
	check(true, int32(runtime.NumCPU()))
	set(false, &one)
	check(false, int32(runtime.NumCPU()))

	if strconv.IntSize == 64 {
		// Both values would truncate to zero when converted directly.
		wide := int64(1) << 32
		negative, positive := int(-wide), int(wide)
		t.Run("large negative means default", func(t *testing.T) {
			server := newGenerationRPC(t, nil)
			_, err := handleSetGenerate(server, btcjson.NewSetGenerateCmd(true, &negative), nil)
			require.NoError(t, err)
			require.True(t, server.cfg.CPUMiner.IsMining())
			require.Equal(t, int32(runtime.NumCPU()), server.cfg.CPUMiner.NumWorkers())
		})
		set(true, &one)
		_, err := handleSetGenerate(s, btcjson.NewSetGenerateCmd(true, &positive), nil)
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, btcjson.ErrRPCInvalidParameter, rpcErr.Code)
		check(true, 1)
		set(false, &positive)
		check(false, 1)
	}
}
