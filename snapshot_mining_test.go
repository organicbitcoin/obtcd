// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/internal/testsnapshot"
	"github.com/stretchr/testify/require"
)

func TestSnapshotContinuousMining(t *testing.T) {
	const end = 410
	var src string
	f := filepath.Join(t.TempDir(), "regtest.obs")
	withRestartNode(t, snapshotArgs(t), func(s *server) {
		for i := 0; i < end/10; i++ {
			generateRestartBlocks(t, s, 10)
		}
		src = blockDbPath(cfg.DbType)
	})
	exported, err := testsnapshot.Pack(context.Background(), src, f, &chaincfg.ObtcRegTestParams, end)
	require.NoError(t, err)
	b, err := os.ReadFile(f)
	require.NoError(t, err)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(b) }))
	defer remote.Close()
	args := append(snapshotArgs(t), "--snapshotsource="+remote.URL+"/checkpoint", "--snapshotpin="+exported.Pin)
	withRestartNode(t, args, func(s *server) {
		require.EqualValues(t, end, s.chain.BestSnapshot().Height)
		checkContinuousMining(t, s, true)
	})
}
