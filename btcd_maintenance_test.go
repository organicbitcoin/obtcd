// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcutil"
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
	checkStored := func() {
		t.Helper()
		db, err := database.Open(cfg.DbType, blockDbPath(cfg.DbType), blockDbNetwork())
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		idx, err := expiryindex.NewExpiryIndex(db, activeNetParams.Params)
		require.NoError(t, err)
		snapshot, err := idx.GetAccumulatorSnapshot()
		require.NoError(t, err)
		require.Equal(t, want.Snapshot, snapshot)
		audit, err := idx.AuditStats()
		require.NoError(t, err)
		require.Equal(t, want.Stats, *audit)
		stats, err := idx.GetStats()
		require.NoError(t, err)
		require.Equal(t, audit, stats)
		rows, err := idx.ReapPrefixCandidates(1000, 1000)
		require.NoError(t, err)
		require.Equal(t, want.Candidates, rows)
	}
	// A maintenance invocation may request a new pruning policy and
	// expiry rebuild together. Reject an incompatible policy before
	// dropping any state, including the already populated expiry index.
	for _, option := range []struct{ enable, drop string }{
		{"--txindex", "--droptxindex"},
		{"--addrindex", "--dropaddrindex"},
	} {
		require.Equal(t, want.Snapshot, runMaintenanceNode(t, append(args, option.enable)))
		bad := append(args, "--prune=1536", "--reindex-expiry")
		require.ErrorContains(t, requireNodeStartupError(t, bad), option.drop)
		checkStored()
	}
	for _, options := range [][]string{append(args, "--reindex-expiry"), args} {
		got := runMaintenanceNode(t, options)
		require.Equal(t, want.Snapshot, got)
		checkStored()
	}
}

// Failed startup must not advertise readiness or leave a database lock
// behind. Stop the node as well if a regression lets it start.
func requireNodeStartupError(t *testing.T, args []string) error {
	t.Helper()
	os.Args = args
	ready := make(chan *server)
	done := make(chan error, 1)
	go func() { done <- btcdMain(ready) }()
	select {
	case err := <-done:
		require.Error(t, err)
		require.Nil(t, logRotator)
		return err
	case s := <-ready:
		_ = s.Stop()
		t.Fatalf("unexpected node startup, stopped with %v", <-done)
	case <-time.After(15 * time.Second):
		t.Fatal("waiting for failed node startup")
	}
	return nil
}

// Start with a closed, indexed OBTC store. Verify that recovery never
// resets it when a restore is incomplete, including a missing prefix
// that looks like a pruned database.
func TestNodeMainDatabaseRestore(t *testing.T) {
	for _, part := range []string{"block", "metadata", "prefix", "short tail", "extra tail"} {
		t.Run(part, func(t *testing.T) {
			args := append(nodeMainArgs(t), "--expiryindex", "--txindex", "--addrindex")
			want := runMaintenanceNode(t, args)
			dir := blockDbPath(cfg.DbType)
			file := filepath.Join(dir, "000000000.fdb")
			data, err := os.ReadFile(file)
			require.NoError(t, err)
			require.NotEmpty(t, data)
			target := file
			if part == "metadata" {
				target = filepath.Join(dir, "metadata")
			}
			saved := target + ".saved"
			require.NoError(t, os.Rename(target, saved))
			switch part {
			case "short tail":
				require.NoError(t, os.WriteFile(file, data[:len(data)-1], 0600))
			case "extra tail":
				require.NoError(t, os.WriteFile(file, append(data, 0), 0600))
			case "prefix":
				next := filepath.Join(dir, "000000001.fdb")
				require.NoError(t, os.WriteFile(next, data, 0600))
			}
			if part != "extra tail" {
				var dbErr database.Error
				err := requireNodeStartupError(t, append(args, "--reindex-expiry"))
				require.ErrorAs(t, err, &dbErr)
				require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
				switch part {
				case "prefix":
					next := filepath.Join(dir, "000000001.fdb")
					restored, err := os.ReadFile(next)
					require.NoError(t, err)
					require.Equal(t, data, restored)
					require.NoFileExists(t, file)
					require.NoError(t, os.Rename(next, next+".saved"))
				case "short tail":
					short, err := os.ReadFile(file)
					require.NoError(t, err)
					require.Equal(t, data[:len(data)-1], short)
					require.NoError(t, os.Rename(file, file+".short"))
				case "metadata":
					require.NoDirExists(t, target)
				default:
					require.NoFileExists(t, target)
				}
				require.NoError(t, os.Rename(saved, target))
			}
			require.Equal(t, want, runMaintenanceNode(t, args))
			restored, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, data, restored)
		})
	}
}

func TestNodeMainBlockFileFlushFailure(t *testing.T) {
	block := btcutil.NewBlock(generatePeerBlock(t))
	args := append(nodeMainArgs(t), "--expiryindex")
	genesis := runMaintenanceNode(t, args)
	file := filepath.Join(blockDbPath(cfg.DbType), "000000000.fdb")
	original, err := os.ReadFile(file)
	require.NoError(t, err)
	var complete []byte
	submit := func(shorten bool) error {
		t.Helper()
		os.Args = args
		ready := make(chan *server)
		done := make(chan error, 1)
		go func() { done <- btcdMain(ready) }()
		var node *server
		select {
		case node = <-ready:
		case err := <-done:
			t.Fatalf("exited before database handoff: %v", err)
		case <-time.After(15 * time.Second):
			t.Fatal("waiting for database handoff")
		}
		// Stop the worker and wait for database closure even if an
		// assertion aborts the subtest before the explicit shutdown.
		joined := false
		defer func() {
			if !joined {
				_ = node.Stop()
				<-done
			}
		}()
		require.Equal(t, genesis.TipHash, node.chain.BestSnapshot().Hash)
		orphan, err := node.syncManager.ProcessBlock(block, blockchain.BFNone)
		require.NoError(t, err)
		require.False(t, orphan)
		require.Equal(t, *block.Hash(), node.chain.BestSnapshot().Hash)
		if shorten {
			complete, err = os.ReadFile(file)
			require.NoError(t, err)
			require.Greater(t, len(complete), len(original))
			require.NoError(t, os.Truncate(file, int64(len(complete)-1)))
		}
		_ = node.Stop()
		select {
		case err := <-done:
			joined = true
			require.Nil(t, logRotator)
			return err
		case <-time.After(15 * time.Second):
			joined = true
			t.Fatal("waiting for database close")
		}
		return nil
	}
	err = submit(true)
	require.True(t, database.IsCorruption(err), "%v", err)
	require.ErrorContains(t, err, "close block database")
	require.NoError(t, os.WriteFile(file, complete, 0600))
	// The failed flush must leave metadata at the previous checkpoint.
	// Reopen reconciles its tail and the same valid block can be resubmitted.
	require.NoError(t, submit(false))
	tip := runMaintenanceNode(t, args)
	require.Equal(t, *block.Hash(), tip.TipHash)
	got, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, complete, got)
}

func TestNodeMainUpgradeRetry(t *testing.T) {
	args := nodeMainArgs(t)
	p := legacyFixture(t)
	legacyFile(t, defaultConfigFile, "maxpeers=17\n")
	src := filepath.Join(p.db, "btcd.db")
	dst := filepath.Join(p.data, "mainnet", "blocks_sqlite.db")
	aside := filepath.Join(p.root, "aside")
	legacyFile(t, src, "original")
	legacyFile(t, dst, "existing")
	heap := filepath.Join(p.root, "heap.gz")
	os.Args = append(args, "--datadir="+p.data, "--configfile="+defaultConfigFile,
		"--memprofile="+heap, "--dropcfindex")
	require.ErrorIs(t, btcdMain(nil), os.ErrExist)
	require.Nil(t, logRotator)
	checkProfileFile(t, heap)
	checkLegacyFile(t, src, "original")
	checkLegacyFile(t, dst, "existing")
	require.NoDirExists(t, blockDbPath(cfg.DbType))

	// Resume the same command after the operator moves the conflicting
	// destination. The new heap profile must replace the prior stream.
	require.NoError(t, os.Rename(dst, aside))
	require.NoError(t, os.WriteFile(heap, make([]byte, 1<<20), 0600))
	require.NoError(t, btcdMain(nil))
	require.Nil(t, logRotator)
	checkProfileFile(t, heap)
	require.Equal(t, 17, cfg.MaxPeers)
	require.NoFileExists(t, src)
	checkLegacyFile(t, aside, "existing")
	checkLegacyFile(t, dst, "original")
	require.DirExists(t, blockDbPath(cfg.DbType))
}

func TestNodeMainDropPreflight(t *testing.T) {
	for _, target := range []string{"address", "transaction", "filter"} {
		t.Run(target, func(t *testing.T) {
			args := nodeMainArgs(t)
			startup := append(args, "--txindex", "--addrindex", "--expiryindex")
			want := runMaintenanceNode(t, startup)
			command := append(args, "--droptxindex", "--dropcfindex")
			changeMarker := func(repair bool) {
				t.Helper()
				db, err := database.Open(cfg.DbType, blockDbPath(cfg.DbType), blockDbNetwork())
				require.NoError(t, err)
				defer func() { require.NoError(t, db.Close()) }()
				keys := map[string][]byte{
					"address":     indexers.NewAddrIndex(db, activeNetParams.Params).Key(),
					"transaction": indexers.NewTxIndex(db).Key(),
					"filter":      indexers.NewCfIndex(db, activeNetParams.Params).Key(),
				}
				require.NoError(t, db.Update(func(tx database.Tx) error {
					require.Equal(t, indexers.IndexState{TxIndex: true, AddrIndex: true, CfIndex: true},
						indexers.InitializedIndexes(tx))
					tips := tx.Metadata().Bucket([]byte("idxtips"))
					marker := append([]byte{'d'}, keys[target]...)
					if repair {
						require.Equal(t, []byte("incomplete"), tips.Get(marker))
						return tips.Delete(marker)
					}
					return tips.Put(marker, []byte("incomplete"))
				}))
			}
			changeMarker(false)
			os.Args = command
			var damaged database.Error
			require.ErrorAs(t, btcdMain(nil), &damaged)
			require.Equal(t, database.ErrCorruption, damaged.ErrorCode)
			require.Nil(t, logRotator)
			changeMarker(true)
			require.NoError(t, btcdMain(nil))
			require.Equal(t, want, runMaintenanceNode(t, startup))
		})
	}
}
