//go:build rpctest

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package rpctest

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/stretchr/testify/require"
)

// A successful stop needs both a reply to the caller and a clean exit
// without the harness sending its own shutdown signal.
func TestRPCNodeStop(t *testing.T) {
	for _, transport := range []string{"http", "websocket"} {
		t.Run(transport, func(t *testing.T) {
			h, err := New(&chaincfg.ObtcRegTestParams, nil, []string{"--expiryindex"}, "")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, h.TearDown()) })
			require.NoError(t, h.SetUp(false, 0))
			client := h.Client
			if transport == "http" {
				cfg := h.RPCConfig()
				cfg.HTTPPostMode = true
				client, err = rpcclient.New(&cfg, nil)
				require.NoError(t, err)
				t.Cleanup(func() {
					client.Shutdown()
					client.WaitForShutdown()
				})
			}
			const height = 145
			blocks, err := client.Generate(height)
			require.NoError(t, err)
			require.Len(t, blocks, height)
			child := h.node.cmd.Process
			timeout := time.AfterFunc(15*time.Second, func() { _ = child.Kill() })
			defer timeout.Stop()
			reply, err := client.RawRequest("stop", nil)
			exitErr := h.node.cmd.Wait()
			require.NoError(t, exitErr)
			require.NoError(t, err)
			require.JSONEq(t, `"btcd stopping."`, string(reply))

			// Inspect the stopped store before any startup replay could
			// repair a missing checkpoint.
			path := filepath.Join(h.node.config.dataDir, h.ActiveNet.Name, "blocks_ffldb")
			db, err := database.Open("ffldb", path, h.ActiveNet.Net)
			require.NoError(t, err)
			defer func() { require.NoError(t, db.Close()) }()
			tip, err := blockchain.BestSnapshotFromDB(db)
			require.NoError(t, err)
			require.EqualValues(t, height, tip.Height)
			require.Equal(t, blocks[height-1], &tip.Hash)
			require.Equal(t, &tip.Hash, tip.UTXOStateHash)
			idx, err := expiryindex.NewExpiryIndex(db, h.ActiveNet)
			require.NoError(t, err)
			snapshot, err := idx.GetAccumulatorSnapshot()
			require.NoError(t, err)
			require.Equal(t, tip.Hash, snapshot.TipHash)
		})
	}
}
