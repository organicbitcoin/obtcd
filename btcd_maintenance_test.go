// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"os"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// runMaintenanceNode starts the isolated regtest fixture and waits until
// the chain and all requested indexes are available before shutting down.
func runMaintenanceNode(t *testing.T, args []string) expiryindex.AccumulatorSnapshot {
	t.Helper()
	os.Args = args
	ready := make(chan *server)
	done := make(chan error, 1)
	go func() { done <- btcdMain(ready) }()
	var running *server
	select {
	case running = <-ready:
	case err := <-done:
		t.Fatalf("exited before index startup: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("waiting for index startup")
	}
	snapshot, readErr := running.expiryIndex.GetAccumulatorSnapshot()
	select {
	case shutdownRequestChannel <- struct{}{}:
	case err := <-done:
		t.Fatalf("exited before shutdown: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("requesting shutdown")
	}
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("waiting for shutdown")
	}
	require.NoError(t, readErr)
	require.Nil(t, logRotator)
	return snapshot
}

func TestNodeMainIndexMaintenance(t *testing.T) {
	const (
		addr = "--dropaddrindex"
		tx   = "--droptxindex"
		cf   = "--dropcfindex"
	)
	for _, tc := range []struct {
		name  string
		flags []string
		want  indexers.IndexState
	}{
		{"address", []string{addr}, indexers.IndexState{TxIndex: true, CfIndex: true}},
		{"transaction", []string{tx}, indexers.IndexState{CfIndex: true}},
		{"filter", []string{cf}, indexers.IndexState{TxIndex: true, AddrIndex: true}},
		{"address and transaction", []string{addr, tx}, indexers.IndexState{CfIndex: true}},
		{"filter and address", []string{cf, addr}, indexers.IndexState{TxIndex: true}},
		{"transaction and filter", []string{tx, cf}, indexers.IndexState{}},
		{"all", []string{addr, cf, tx}, indexers.IndexState{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := nodeMainArgs(t)
			startup := append(args, "--txindex", "--addrindex", "--expiryindex")
			wantSnapshot := runMaintenanceNode(t, startup)
			inspect := func(want indexers.IndexState) {
				t.Helper()
				db, err := database.Open(cfg.DbType, blockDbPath(cfg.DbType), blockDbNetwork())
				require.NoError(t, err)
				defer func() { require.NoError(t, db.Close()) }()
				var got indexers.IndexState
				require.NoError(t, db.View(func(dbTx database.Tx) error {
					got = indexers.InitializedIndexes(dbTx)
					return nil
				}))
				require.Equal(t, want, got)
				best, err := blockchain.BestSnapshotFromDB(db)
				require.NoError(t, err)
				require.Equal(t, wantSnapshot.TipHash, best.Hash)
				require.Equal(t, wantSnapshot.TipHeight, best.Height)
				idx, err := expiryindex.NewExpiryIndex(db, activeNetParams.Params)
				require.NoError(t, err)
				snapshot, err := idx.GetAccumulatorSnapshot()
				require.NoError(t, err)
				require.Equal(t, wantSnapshot, snapshot)
			}
			all := indexers.IndexState{TxIndex: true, AddrIndex: true, CfIndex: true}
			inspect(all)
			if tc.name == "all" {
				for _, invalid := range [][]string{
					{"--reindex-expiry", addr, cf, tx},
					{"--addrindex", tx, cf},
					{"--txindex", tx, addr},
					{addr, tx, cf, "extra"},
				} {
					os.Args = append(args, invalid...)
					require.Error(t, btcdMain(nil))
					require.Nil(t, logRotator)
					inspect(all)
				}
			}
			for range 2 {
				os.Args = append(args, tc.flags...)
				require.NoError(t, btcdMain(nil))
				require.Nil(t, logRotator)
				inspect(tc.want)
			}
			if tc.name == "all" {
				// Rebuilding expiry is a startup operation. It must not
				// inherit a drop-and-exit request from a previous run.
				got := runMaintenanceNode(t, append(startup, "--reindex-expiry"))
				require.Equal(t, wantSnapshot, got)
				inspect(all)
			}
		})
	}
}

// Rebuild the index through the command line on a nonempty, stopped
// database, then open it again without the maintenance flag.
func TestNodeMainReindexExpiry(t *testing.T) {
	args := append(nodeMainArgs(t), "--expiryindex", "--nocfilters")
	runMaintenanceNode(t, args)
	var want expiryForkState
	func() {
		db, err := database.Open(cfg.DbType, blockDbPath(cfg.DbType), blockDbNetwork())
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		fixture := newPreviewOnDB(t, db, 144, 5)
		require.NoError(t, fixture.cfg.Chain.FlushUtxoCache(blockchain.FlushRequired))
		want = readExpiryForkState(t, fixture)
		require.Positive(t, want.Stats.TotalUTXOs)
	}()
	for _, options := range [][]string{append(args, "--reindex-expiry"), args} {
		got := runMaintenanceNode(t, options)
		require.Equal(t, want.Snapshot, got)
		func() {
			db, err := database.Open(cfg.DbType, blockDbPath(cfg.DbType), blockDbNetwork())
			require.NoError(t, err)
			defer func() { require.NoError(t, db.Close()) }()
			idx, err := expiryindex.NewExpiryIndex(db, activeNetParams.Params)
			require.NoError(t, err)
			audit, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, want.Stats, *audit)
			stats, err := idx.GetStats()
			require.NoError(t, err)
			require.Equal(t, audit, stats)
			rows, err := idx.ReapPrefixCandidates(1000, 1000)
			require.NoError(t, err)
			require.Equal(t, want.Candidates, rows)
		}()
	}
}
