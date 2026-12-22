//go:build rpctest

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/stretchr/testify/require"
)

// Cross-check rendered status, raw block history and expiry rows against
// the same temporary node before, during and after a disconnect.
func TestStatusWithOBTCNode(t *testing.T) {
	h, err := rpctest.New(&chaincfg.ObtcRegTestParams, nil, []string{"--expiryindex"}, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.TearDown()) })
	require.NoError(t, h.SetUp(true, 44))
	conn := h.RPCConfig()
	cert := filepath.Join(t.TempDir(), "node cert.pem")
	require.NoError(t, os.WriteFile(cert, conn.Certificates, 0600))
	args := []string{"--obtcregtest", "--rpcserver=" + conn.Host, "--rpccert=" + cert, "--rpcuser=" + conn.User, "--rpcpass=" + conn.Pass, "--rpctimeout=10s"}
	cfg, err := loadConfig(args)
	require.NoError(t, err)
	node := devnetNode{Name: "local", RPCServer: conn.Host}
	source := newRPCDevnetDiagnosticsSource(cfg)
	blocks := rpcDevnetBlockFetcher{cfg: cfg}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	check := func(height int32, reaps int) {
		t.Helper()
		best, err := h.Client.GetBestBlockHash()
		require.NoError(t, err)
		called := false
		code := runStatus(args, io.Discard, io.Discard, func(_ string, handler http.Handler) error {
			called = true
			w := readDashboard(handler, "/status")
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var s statusSnapshot
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &s))
			require.Equal(t, height, s.Chain.Blocks)
			require.Equal(t, best.String(), s.Chain.BestBlockHash)
			require.Equal(t, s.Chain.BestBlockHash, s.Tips.ActiveHash)
			require.Empty(t, s.Warnings)
			require.True(t, s.ExpiryIndex.Available)
			require.Equal(t, height, s.ExpiryIndex.TipHeight)
			require.True(t, s.ExpiryCommitment.Available && s.ExpiryCommitment.Active)
			require.Equal(t, best.String(), s.ExpiryCommitment.TipHash)
			require.True(t, s.ReapPlan.Available && s.ReapPlan.Active)
			require.Equal(t, height+1, s.ReapPlan.Height)
			require.Equal(t, http.StatusOK, readDashboard(handler, "/healthz").Code)
			return nil
		})
		require.Zero(t, code)
		require.True(t, called)
		page, err := source.LoadExpiryOrdering(ctx, node, height+1, height+144, 3)
		require.NoError(t, err)
		require.Equal(t, height, page.TipHeight)
		require.Equal(t, 3, page.Returned)
		require.True(t, page.Truncated)
		require.Equal(t, 1, page.PreviewPicked)

		history, err := source.LoadReapHistory(ctx, node, 3)
		require.NoError(t, err)
		require.Equal(t, reaps, history.BlocksWithREAP)
		require.Equal(t, best.String(), history.Blocks[2].Hash)
		for _, block := range history.Blocks {
			if block.HasREAP {
				require.True(t, block.TotalsMatch)
				require.Zero(t, block.MissingPrevouts)
				require.Equal(t, 1, block.InputCount)
			}
		}
		for _, mode := range []devnetBlockViewMode{devnetBlockViewModeRaw, devnetBlockViewModeRPC} {
			rows, err := blocks.FetchRecentBlocks(ctx, node, 3, mode)
			require.NoError(t, err)
			require.Len(t, rows, 3)
			for i, row := range rows {
				require.Equal(t, history.Blocks[2-i].Hash, row.Hash)
				require.Equal(t, int64(height)-int64(i), row.Height)
				require.True(t, json.Valid([]byte(row.PrettyJSON)))
			}
		}
	}
	check(144, 0)
	added, err := h.Client.Generate(2)
	require.NoError(t, err)
	require.Len(t, added, 2)
	check(146, 2)
	require.NoError(t, h.Client.InvalidateBlock(added[1]))
	check(145, 1)
	require.NoError(t, h.Client.ReconsiderBlock(added[1]))
	check(146, 2)
}
