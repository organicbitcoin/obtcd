// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build (obtcshared || obtcsnapshot) && (darwin || linux)

package main

import (
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

// "Automatic generation disabled" should permit stopping and explicit
// single-block requests. A server with no peers cannot mine on its own.
func checkContinuousMining(t *testing.T, s *server, managed bool) {
	t.Helper()
	r := &rpcServer{cfg: rpcserverConfig{DB: s.db, CPUMiner: s.cpuMiner, Chain: s.chain, ChainParams: s.chainParams}}
	before := s.chain.BestSnapshot().Hash
	defer r.cfg.CPUMiner.Stop()
	require.Zero(t, s.ConnectedCount())
	require.False(t, s.cpuMiner.IsMining())
	call := func(start bool, n *int) error {
		_, err := handleSetGenerate(r, btcjson.NewSetGenerateCmd(start, n), nil)
		return err
	}
	one, zero := 1, 0
	require.NoError(t, call(false, &one))
	require.NoError(t, call(true, &zero))
	require.False(t, s.cpuMiner.IsMining())
	if managed {
		workers := s.cpuMiner.NumWorkers()
		negative := -1
		for _, limit := range []*int{&one, nil, &negative} {
			var rpcErr *btcjson.RPCError
			require.ErrorAs(t, call(true, limit), &rpcErr)
			require.Equal(t, btcjson.ErrRPCMisc, rpcErr.Code)
			require.Contains(t, rpcErr.Message, "Continuous CPU mining is disabled")
			require.False(t, s.cpuMiner.IsMining())
			require.Equal(t, workers, s.cpuMiner.NumWorkers())
		}
	} else {
		require.NoError(t, call(true, &one))
		require.True(t, s.cpuMiner.IsMining())
	}
	require.NoError(t, call(false, nil))
	require.False(t, s.cpuMiner.IsMining())
	require.Equal(t, before, s.chain.BestSnapshot().Hash)
	reply, onceErr := handleGenerate(r, btcjson.NewGenerateCmd(1), nil)
	require.NoError(t, onceErr)
	require.Len(t, reply.([]string), 1)
	require.Equal(t, reply.([]string)[0], s.chain.BestSnapshot().Hash.String())
	require.False(t, s.cpuMiner.IsMining())
}
