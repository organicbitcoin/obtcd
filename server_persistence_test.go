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
	"testing"
	"time"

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
