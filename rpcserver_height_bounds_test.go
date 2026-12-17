// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"math"
	"strconv"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

func TestRPCBlockHashHeightRange(t *testing.T) {
	s := newPreviewRPC(t, 3, 0)
	for _, h := range []int64{0, 1, 3} {
		got, err := handleGetBlockHash(s, btcjson.NewGetBlockHashCmd(h), nil)
		require.NoError(t, err)
		hash, err := s.cfg.Chain.BlockHashByHeight(int32(h))
		require.NoError(t, err)
		require.Equal(t, hash.String(), got)
	}
	for _, h := range []int64{-1, 4, math.MaxInt32 + 1, 1 << 32, 1<<32 + 1, -(1 << 32), math.MinInt64, math.MaxInt64} {
		got, err := handleGetBlockHash(s, btcjson.NewGetBlockHashCmd(h), nil)
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr, "height %d returned %v", h, got)
		require.Equal(t, btcjson.RPCErrorCode(btcjson.ErrRPCOutOfRange), rpcErr.Code)
	}
}

func TestRPCNetworkHashRateRange(t *testing.T) {
	s := newPreviewRPC(t, 3, 0)
	rate := func(blocks, height int) float64 {
		t.Helper()
		got, err := handleGetNetworkHashPS(s, btcjson.NewGetNetworkHashPSCmd(&blocks, &height), nil)
		require.NoError(t, err)
		return got.(float64)
	}
	all := rate(3, 3)
	require.Positive(t, all)
	first, err := s.cfg.Chain.BlockByHeight(1)
	require.NoError(t, err)
	header := first.MsgBlock().Header
	seconds := header.Timestamp.Sub(s.cfg.ChainParams.GenesisBlock.Header.Timestamp).Seconds()
	work, _ := blockchain.CalcWork(header.Bits).Float64()
	require.Equal(t, work/seconds, rate(1, 1))
	require.Equal(t, all, rate(-1, -1))
	require.Equal(t, all, rate(120, 3))
	require.Zero(t, rate(120, 0))
	require.Zero(t, rate(120, 4))
	if strconv.IntSize == 64 {
		big := int64(1) << 32
		require.Zero(t, rate(120, int(big+1)))
		require.Zero(t, rate(120, int(big-1)))
		require.Equal(t, all, rate(120, int(-big+1)))
		require.Equal(t, all, rate(int(big+1), 3))
		require.Equal(t, all, rate(int(-big+1), 3))
	}
	quit := make(chan struct{})
	close(quit)
	_, err = handleGetNetworkHashPS(s, btcjson.NewGetNetworkHashPSCmd(nil, nil), quit)
	require.ErrorIs(t, err, ErrClientQuit)
}
