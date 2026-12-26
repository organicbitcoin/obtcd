// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestShutdownPeerPersistence(t *testing.T) {
	for _, event := range []string{"success", "read failed", "rename failed", "both saves failed"} {
		t.Run(event, func(t *testing.T) {
			db := startupDB(t)
			cfg.DisableListen = true
			cfg.DisableRPC = true
			file := filepath.Join(cfg.DataDir, "peers.json")
			const damaged = "{damaged"
			if event == "read failed" || event == "both saves failed" {
				require.NoError(t, os.WriteFile(file, []byte(damaged), 0o600))
			}
			store := db
			feeErr := errors.New("estimator snapshot failed")
			if event == "both saves failed" {
				store = &estimateFaultDB{db, "put", feeErr}
			}
			s, err := newServer(nil, nil, nil, store, activeNetParams.Params, nil)
			require.NoError(t, err)
			s.Start()
			t.Cleanup(func() { _ = s.Stop(); s.WaitForShutdown() })
			// A query synchronizes with the completed initial address load.
			require.Zero(t, s.ConnectedCount())
			if event == "rename failed" {
				require.NoError(t, os.Mkdir(file, 0o700))
			}
			err = s.Stop()
			s.WaitForShutdown()
			switch event {
			case "success":
				require.NoError(t, err)
				data, readErr := os.ReadFile(file)
				require.NoError(t, readErr)
				require.True(t, json.Valid(data))
			case "read failed", "both saves failed":
				var syntax *json.SyntaxError
				require.ErrorAs(t, err, &syntax)
				data, readErr := os.ReadFile(file)
				require.NoError(t, readErr)
				require.Equal(t, damaged, string(data))
			case "rename failed":
				var rename *os.LinkError
				require.ErrorAs(t, err, &rename)
				require.Equal(t, file, rename.New)
			}
			if event == "both saves failed" {
				require.ErrorIs(t, err, feeErr)
				require.Empty(t, storedEstimate(t, db))
			} else {
				require.NotEmpty(t, storedEstimate(t, db))
			}
			temps, err := filepath.Glob(filepath.Join(cfg.DataDir, ".peers-*.tmp"))
			require.NoError(t, err)
			require.Empty(t, temps)
		})
	}
}

// Once shutdown starts, every waiter should learn the result of the same
// final database write. A subsequent call cannot make a failed save succeed.
func TestShutdownFailureSharedByWaiters(t *testing.T) {
	db := startupDB(t)
	cfg.DisableListen = true
	cfg.DisableRPC = true
	failure := errors.New("estimator write failed")
	fault := &estimateFaultDB{db, "put", failure}
	s, err := newServer(nil, nil, nil, fault, activeNetParams.Params, nil)
	require.NoError(t, err)
	s.Start()
	const callers = 8
	begin := make(chan struct{})
	results := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-begin
			results <- s.Stop()
		}()
	}
	close(begin)
	wg.Wait()
	s.WaitForShutdown()
	close(results)
	for result := range results {
		require.ErrorIs(t, result, failure)
	}
	fault.operation = ""
	require.ErrorIs(t, s.Stop(), failure)
	require.Empty(t, storedEstimate(t, db), "a repeated Stop retried the write")
}

type failNextUpdateDB struct {
	database.DB
	fail       atomic.Bool
	err        error
	beforeFail func()
}

func (db *failNextUpdateDB) Update(f func(database.Tx) error) error {
	if db.fail.CompareAndSwap(true, false) {
		if db.beforeFail != nil {
			db.beforeFail()
		}
		return db.err
	}
	return db.DB.Update(f)
}

// The node must deliver the block result and finish shutdown without a
// second interrupt, even if nobody is receiving the service notification.
func TestNodeStorageFailureLifecycle(t *testing.T) {
	for _, test := range []struct {
		name         string
		failure      error
		flushFailure error
		blockReady   bool
		transient    bool
	}{
		{name: "disk full before handoff", failure: &os.PathError{Op: "write", Path: "blocks", Err: syscall.ENOSPC}, blockReady: true},
		{name: "quota after handoff", failure: syscall.EDQUOT},
		{name: "database error", failure: database.Error{ErrorCode: database.ErrCorruption, Description: "unreadable record"}},
		{name: "block and final flush", failure: syscall.ENOSPC, flushFailure: errors.New("checkpoint write failed")},
		{name: "temporary write failure", failure: errors.New("temporary write failure"), transient: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := &failNextUpdateDB{DB: startupDB(t), err: test.failure}
			if test.flushFailure != nil {
				flush := &failNextUpdateDB{DB: db.DB, err: test.flushFailure}
				db.DB = flush
				db.beforeFail = func() { flush.fail.Store(true) }
			}
			cfg.DisableListen = true
			cfg.BlockMaxWeight = defaultBlockMaxWeight
			s, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
			require.NoError(t, err)
			stop := make(chan struct{})
			interrupt := sync.OnceFunc(func() { close(stop) })
			ready := make(chan *server)
			done := make(chan struct{})
			var result error
			go func() {
				result = runNodeServer(s, ready, stop)
				close(done)
			}()
			t.Cleanup(func() {
				interrupt()
				<-done
			})
			if !test.blockReady {
				select {
				case started := <-ready:
					require.Same(t, s, started)
				case <-time.After(5 * time.Second):
					t.Fatal("waiting for service handoff")
				}
			}
			// A handled query confirms the server workers have started.
			require.Zero(t, s.ConnectedCount())
			template, err := s.rpcServer.cfg.Generator.NewBlockTemplate(nil)
			require.NoError(t, err)
			block := btcutil.NewBlock(template.Block)
			submit := func(node *server) error {
				_, err := node.rpcServer.cfg.SyncMgr.SubmitBlock(block, blockchain.BFNoPoWCheck)
				return err
			}
			db.fail.Store(true)
			require.ErrorIs(t, submit(s), test.failure)
			require.False(t, db.fail.Load())
			require.Equal(t, *activeNetParams.GenesisHash, s.chain.BestSnapshot().Hash)
			if test.transient {
				require.NoError(t, submit(s))
				require.Equal(t, *block.Hash(), s.chain.BestSnapshot().Hash)
				interrupt()
			}
			waitStorageShutdown(t, s, done)
			require.NotEmpty(t, storedEstimate(t, db))
			if test.transient {
				require.NoError(t, result)
				return
			}
			require.ErrorIs(t, result, test.failure)
			require.ErrorIs(t, s.Stop(), test.failure)
			if test.flushFailure != nil {
				require.ErrorIs(t, result, test.flushFailure)
				require.ErrorContains(t, result, "flush UTXO cache")
			}

			// A restart with working storage can accept the same block.
			next, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
			require.NoError(t, err)
			next.Start()
			t.Cleanup(func() { require.NoError(t, next.Stop()) })
			require.NoError(t, submit(next))
			require.Equal(t, *block.Hash(), next.chain.BestSnapshot().Hash)
		})
	}
}

// Fail the final UTXO cache update once. Saving the estimator still needs
// to run, and its success must not hide the earlier database failure.
func TestShutdownUTXOFlushFailure(t *testing.T) {
	db := &failNextUpdateDB{DB: startupDB(t), err: errors.New("injected final flush error")}
	cfg.DisableListen, cfg.DisableRPC = true, true
	s, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
	require.NoError(t, err)
	s.Start()
	t.Cleanup(func() { _ = s.Stop(); s.WaitForShutdown() })
	require.Zero(t, s.ConnectedCount())
	require.Zero(t, s.syncManager.SyncPeerID())
	db.fail.Store(true)
	err = s.Stop()
	s.WaitForShutdown()
	require.False(t, db.fail.Load())
	require.NotEmpty(t, storedEstimate(t, db))
	require.ErrorIs(t, err, db.err)
	require.ErrorContains(t, err, "flush UTXO cache")
	require.ErrorIs(t, s.syncManager.Stop(), db.err)
	require.ErrorIs(t, s.Stop(), db.err)
}

// Closing a late connection must not wait behind disk I/O. Other Stop
// callers, on the other hand, need the final persistence result.
func TestHandoffDuringShutdownFlush(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	db := &failNextUpdateDB{
		DB: startupDB(t), err: errors.New("slow final flush"),
		beforeFail: func() { close(entered); <-release },
	}
	cfg.DisableListen, cfg.DisableRPC = true, true
	s, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
	require.NoError(t, err)
	s.Start()
	t.Cleanup(func() { unblock(); _ = s.Stop(); s.WaitForShutdown() })
	require.Zero(t, s.ConnectedCount())
	db.fail.Store(true)
	results := make(chan error, 2)
	go func() { results <- s.Stop() }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not start its final flush")
	}
	c := newHandoffConn(t)
	go func() { results <- s.Stop() }()
	go s.inboundPeerConnected(c)
	select {
	case <-c.closed:
		require.Zero(t, c.remoteCalls.Load())
	case err := <-results:
		t.Fatalf("premature shutdown result: %v", err)
	case <-time.After(time.Second):
		t.Error("late socket was held by the final flush")
	}
	unblock()
	for range 2 {
		select {
		case result := <-results:
			require.ErrorIs(t, result, db.err)
		case <-time.After(5 * time.Second):
			t.Fatal("shutdown result not delivered")
		}
	}
}

func TestShutdownRPCBranchChange(t *testing.T) {
	block := btcutil.NewBlock(generatePeerBlock(t))
	for _, command := range []string{"invalidateblock", "reconsiderblock"} {
		t.Run(command, func(t *testing.T) {
			db := startupDB(t)
			cfg.DisableListen = true
			s, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
			require.NoError(t, err)
			s.Start()
			t.Cleanup(func() { require.NoError(t, s.Stop()); s.WaitForShutdown() })
			orphan, err := s.syncManager.ProcessBlock(block, blockchain.BFNone)
			require.NoError(t, err)
			require.False(t, orphan)
			if command == "reconsiderblock" {
				require.NoError(t, s.chain.InvalidateBlock(block.Hash()))
			}
			tip := s.chain.BestSnapshot().Hash

			// A handler admitted before shutdown can be delayed until
			// after the sync manager's final UTXO checkpoint.
			rpc := s.rpcServer
			require.True(t, rpc.beginRequest())
			finish := sync.OnceFunc(rpc.requests.Done)
			defer finish()
			stopped := make(chan error, 1)
			go func() { stopped <- s.Stop() }()
			select {
			case <-rpc.quit:
			case <-time.After(5 * time.Second):
				t.Fatal("RPC shutdown did not start")
			}
			require.NoError(t, s.syncManager.Stop())
			hash := block.Hash().String()
			var changeErr error
			if command == "reconsiderblock" {
				_, changeErr = handleReconsiderBlock(rpc, btcjson.NewReconsiderBlockCmd(hash), nil)
			} else {
				_, changeErr = handleInvalidateBlock(rpc, btcjson.NewInvalidateBlockCmd(hash), nil)
			}
			finish()
			require.NoError(t, <-stopped)
			best, err := blockchain.BestSnapshotFromDB(db)
			require.NoError(t, err)
			require.Equal(t, &best.Hash, best.UTXOStateHash)
			require.Equal(t, tip, best.Hash)
			requireQueryCode(t, changeErr, btcjson.ErrRPCVerify)
		})
	}
}

func startBranchServer(t *testing.T, db database.DB) *server {
	t.Helper()
	cfg.DisableListen = true
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), activeNetParams.Params)
	require.NoError(t, err)
	cfg.miningAddrs = []btcutil.Address{addr}
	s, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
	require.NoError(t, err)
	s.Start()
	t.Cleanup(func() { require.NoError(t, s.Stop()); s.WaitForShutdown() })
	require.Zero(t, s.ConnectedCount())
	return s
}

// Pause a manual reattach at a notification where the chain lock
// has been released but the command has another block to connect.
func pauseRPCReconsider(t *testing.T, s *server) (*btcutil.Block, func(), <-chan error) {
	t.Helper()
	tip := generateRestartBlocks(t, s, 2)
	first, err := s.chain.BlockHashByHeight(1)
	require.NoError(t, err)
	require.NoError(t, s.chain.InvalidateBlock(first))

	reached, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	s.chain.Subscribe(func(n *blockchain.Notification) {
		if n.Type == blockchain.NTBlockConnected && s.chain.BestSnapshot().Height == 1 {
			close(reached)
			<-release
		}
	})
	rpc := s.rpcServer
	changed := make(chan error, 1)
	require.True(t, rpc.beginRequest())
	go func() {
		defer rpc.requests.Done()
		_, err := handleReconsiderBlock(rpc, btcjson.NewReconsiderBlockCmd(first.String()), nil)
		changed <- err
	}()
	select {
	case <-reached:
	case err := <-changed:
		t.Fatalf("reconsiderblock returned before first notification: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("first block not reattached")
	}
	return tip, unblock, changed
}

func TestShutdownRPCDrainBranch(t *testing.T) {
	db := startupDB(t)
	s := startBranchServer(t, db)
	tip, unblock, changed := pauseRPCReconsider(t, s)
	rpc := s.rpcServer
	drained := make(chan error, 1)
	go func() { drained <- rpc.stopAccepting() }()
	<-rpc.quit
	select {
	case err := <-drained:
		t.Fatalf("RPC shutdown allowed a checkpoint between blocks: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	require.NoError(t, <-changed)
	require.NoError(t, <-drained)
	require.NoError(t, s.Stop())
	best, err := blockchain.BestSnapshotFromDB(db)
	require.NoError(t, err)
	require.Equal(t, *tip.Hash(), best.Hash)
	require.Equal(t, tip.Hash(), best.UTXOStateHash)
}

// Keep the short deadline for reacting to a stop request or storage
// failure. Closing listeners, flushing ffldb and saving peers can take
// longer on a busy runner. Use the same completion bound as node restarts
// and distinguish those failures from a node that never began shutdown.
func waitStorageShutdown(t *testing.T, s *server, done <-chan struct{}) {
	t.Helper()
	select {
	case <-s.quit:
	case <-time.After(5 * time.Second):
		t.Fatal("node did not begin shutdown")
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("node began shutdown but did not complete it")
	}
}

func runStorageTestNode(t *testing.T, db database.DB) (*server, func(), func() error) {
	t.Helper()
	cfg.DisableListen = true
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), activeNetParams.Params)
	require.NoError(t, err)
	cfg.miningAddrs = []btcutil.Address{addr}
	s, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
	require.NoError(t, err)
	stop, ready, done := make(chan struct{}), make(chan *server), make(chan struct{})
	interrupt := sync.OnceFunc(func() { close(stop) })
	var result error
	go func() {
		result = runNodeServer(s, ready, stop)
		close(done)
	}()
	t.Cleanup(func() { interrupt(); <-done })
	select {
	case <-ready:
	case <-done:
		t.Fatalf("node stopped during startup: %v", result)
	case <-time.After(5 * time.Second):
		t.Fatal("waiting for service handoff")
	}
	require.Zero(t, s.ConnectedCount())
	return s, interrupt, func() error {
		t.Helper()
		waitStorageShutdown(t, s, done)
		return result
	}
}

// Manual branch changes run outside the sync manager. They must trigger
// the same shutdown and preserve the cause even during a normal stop.
func TestRPCBranchStorageShutdown(t *testing.T) {
	for _, test := range []struct {
		name                 string
		reconsider, stopping bool
		failure              error
	}{
		{"invalidateblock", false, false, syscall.ENOSPC},
		{"reconsiderblock", true, false, database.Error{ErrorCode: database.ErrCorruption, Description: "block status unavailable"}},
		{"concurrent shutdown", true, true, syscall.EDQUOT},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := &failNextUpdateDB{DB: startupDB(t), err: test.failure}
			s, interrupt, wait := runStorageTestNode(t, db)
			generateRestartBlocks(t, s, 2)
			first, err := s.chain.BlockHashByHeight(1)
			require.NoError(t, err)
			if test.reconsider {
				require.NoError(t, s.chain.InvalidateBlock(first))
			}
			before := s.chain.BestSnapshot().Hash
			if test.stopping {
				db.beforeFail = func() { interrupt(); <-s.quit }
			}
			db.fail.Store(true)
			var got any
			if test.reconsider {
				got, err = handleReconsiderBlock(s.rpcServer, btcjson.NewReconsiderBlockCmd(first.String()), nil)
			} else {
				got, err = handleInvalidateBlock(s.rpcServer, btcjson.NewInvalidateBlockCmd(first.String()), nil)
			}
			require.Nil(t, got)
			requireQueryCode(t, err, btcjson.ErrRPCDatabase)
			require.False(t, db.fail.Load())
			require.ErrorIs(t, wait(), test.failure)
			require.ErrorIs(t, s.Stop(), test.failure)
			require.ErrorIs(t, s.rpcServer.Stop(), test.failure)
			best, err := blockchain.BestSnapshotFromDB(db)
			require.NoError(t, err)
			require.Equal(t, before, best.Hash)
			require.Equal(t, &best.Hash, best.UTXOStateHash)
		})
	}
}

func TestStorageShutdownRPCDrainBranch(t *testing.T) {
	db := &failNextUpdateDB{DB: startupDB(t), err: syscall.ENOSPC}
	s, _, wait := runStorageTestNode(t, db)
	tip, unblock, changed := pauseRPCReconsider(t, s)
	// A storage error while processing a separate block causes the
	// sync manager to start shutdown before the node calls Stop.
	template, err := s.rpcServer.cfg.Generator.NewBlockTemplate(nil)
	require.NoError(t, err)
	db.fail.Store(true)
	_, err = s.syncManager.ProcessBlock(btcutil.NewBlock(template.Block), blockchain.BFNoPoWCheck)
	require.ErrorIs(t, err, db.err)
	select {
	case <-s.syncManager.StorageFailed():
	case <-time.After(5 * time.Second):
		t.Fatal("missing storage failure")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- s.syncManager.Stop() }()
	select {
	case err := <-stopped:
		t.Errorf("sync shutdown did not wait for final block: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	unblock()
	require.NoError(t, <-changed)
	require.ErrorIs(t, wait(), db.err)
	best, err := blockchain.BestSnapshotFromDB(db)
	require.NoError(t, err)
	require.Equal(t, *tip.Hash(), best.Hash)
	require.Equal(t, tip.Hash(), best.UTXOStateHash)
}

func TestFinalCheckpointStopsBranchChanges(t *testing.T) {
	db := startupDB(t)
	s := startBranchServer(t, db)
	tip := generateRestartBlocks(t, s, 1)
	require.NoError(t, s.syncManager.Stop())
	// The RPC server is still accepting work while the node reacts
	// to sync shutdown. No new write may move the checkpoint.
	_, err := handleInvalidateBlock(s.rpcServer, btcjson.NewInvalidateBlockCmd(tip.Hash().String()), nil)
	requireQueryCode(t, err, btcjson.ErrRPCVerify)
	require.Equal(t, *tip.Hash(), s.chain.BestSnapshot().Hash)
	require.NoError(t, s.Stop())
	state, err := blockchain.BestSnapshotFromDB(db)
	require.NoError(t, err)
	require.Equal(t, tip.Hash(), state.UTXOStateHash)
}

// A scheduled shutdown runs Stop outside the node's main goroutine.
// The service must still report the final write failure. A new node
// should recover the selected tip and be able to extend it.
func TestScheduledShutdownWriteRecovery(t *testing.T) {
	for _, stage := range []string{"UTXO flush", "fee estimator"} {
		t.Run(stage, func(t *testing.T) {
			base := startupDB(t)
			cfg.ExpiryIndex = true
			db := &failNextUpdateDB{DB: base, err: syscall.ENOSPC}
			if stage == "fee estimator" {
				db.DB = &estimateFaultDB{base, "put", db.err}
			}
			s, _, wait := runStorageTestNode(t, db)
			tip := generateRestartBlocks(t, s, 4)
			before, hash, err := s.rpcServer.cfg.ExpiryIndex.GetStatsWithTip()
			require.NoError(t, err)
			require.Equal(t, *tip.Hash(), hash)
			db.fail.Store(stage == "UTXO flush")
			s.ScheduleShutdown(0)
			require.ErrorIs(t, wait(), db.err)
			require.ErrorIs(t, s.Stop(), db.err)
			require.False(t, db.fail.Load())
			best, err := blockchain.BestSnapshotFromDB(base)
			require.NoError(t, err)
			require.Equal(t, hash, best.Hash)
			if stage == "fee estimator" {
				require.Equal(t, &hash, best.UTXOStateHash)
				require.Empty(t, storedEstimate(t, base))
			} else {
				require.NotEqual(t, &hash, best.UTXOStateHash)
				require.NotEmpty(t, storedEstimate(t, base))
			}

			next, stop, finish := runStorageTestNode(t, base)
			require.Equal(t, hash, next.chain.BestSnapshot().Hash)
			after, recovered, err := next.rpcServer.cfg.ExpiryIndex.GetStatsWithTip()
			require.NoError(t, err)
			require.Equal(t, hash, recovered)
			require.Equal(t, before, after)
			child := generateRestartBlocks(t, next, 1)
			require.Equal(t, hash, child.MsgBlock().Header.PrevBlock)
			stop()
			require.NoError(t, finish())
			best, err = blockchain.BestSnapshotFromDB(base)
			require.NoError(t, err)
			require.Equal(t, *child.Hash(), best.Hash)
			require.Equal(t, child.Hash(), best.UTXOStateHash)
			require.NotEmpty(t, storedEstimate(t, base))
		})
	}
}
