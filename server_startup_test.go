// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// startupDB creates a fresh node with no discovery, public listeners, or
// outbound destinations. Restore globals after the node shuts down.
func startupDB(t *testing.T) database.DB {
	t.Helper()
	prevCfg, prevParams := cfg, activeNetParams
	t.Cleanup(func() { cfg, activeNetParams = prevCfg, prevParams })
	activeNetParams = &obtcRegTestParams
	cfg = &config{DataDir: t.TempDir(), ObtcRegTest: true, DisableDNSSeed: true,
		MaxPeers: 2, TrickleInterval: time.Second, UtxoCacheMaxSizeMiB: 8,
		DisableTLS: true, RPCListeners: []string{"127.0.0.1:0"}}
	db, err := database.Create("ffldb", filepath.Join(cfg.DataDir, "nodes"), activeNetParams.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

func startupListener(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	return l
}

func startupAddress(t *testing.T) string {
	t.Helper()
	l := startupListener(t)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

func checkReleased(t *testing.T, addr string) {
	t.Helper()
	l, err := net.Listen("tcp4", addr)
	if err != nil {
		t.Errorf("listener %s was not released: %v", addr, err)
		return
	}
	require.NoError(t, l.Close())
}

func storedEstimate(t *testing.T, db database.DB) []byte {
	t.Helper()
	var saved []byte
	require.NoError(t, db.View(func(tx database.Tx) error {
		saved = append(saved, tx.Metadata().Get(mempool.EstimateFeeDatabaseKey)...)
		return nil
	}))
	return saved
}

func writeEstimate(t *testing.T, db database.DB, height int32) []byte {
	t.Helper()
	estimator := mempool.NewFeeEstimator(2, 1)
	block := btcutil.NewBlock(activeNetParams.GenesisBlock)
	block.SetHeight(height)
	require.NoError(t, estimator.RegisterBlock(block))
	saved := estimator.Save()
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().Put(mempool.EstimateFeeDatabaseKey, saved)
	}))
	return saved
}

type startupDBError struct{ database.DB }

func (startupDBError) Update(func(database.Tx) error) error {
	return errors.New("unavailable database")
}

func TestNodeStartupRetry(t *testing.T) {
	for _, scenario := range []string{"database", "permanent peer", "rpc address", "rpc busy"} {
		t.Run(scenario, func(t *testing.T) {
			db := startupDB(t)
			saved := writeEstimate(t, db, 0)
			addr := startupAddress(t)
			listen := []string{addr}
			switch scenario {
			case "database":
				db = startupDBError{db}
			case "permanent peer":
				cfg.ConnectPeers = []string{"127.0.0.1:bad"}
			case "rpc address":
				cfg.RPCListeners = []string{"bad:123"}
			case "rpc busy":
				busy := startupListener(t)
				defer busy.Close()
				cfg.RPCListeners = []string{busy.Addr().String()}
			}
			s, err := newServer(listen, nil, nil, db, activeNetParams.Params, nil)
			require.Error(t, err)
			require.Nil(t, s)
			checkReleased(t, addr)
			if scenario == "database" {
				return
			}
			require.Equal(t, saved, storedEstimate(t, db))
			cfg.ConnectPeers = nil
			cfg.RPCListeners = []string{"127.0.0.1:0"}
			s, err = newServer(listen, nil, nil, db, activeNetParams.Params, nil)
			require.NoError(t, err)
			s.Start()
			defer func() { require.NoError(t, s.Stop()); s.WaitForShutdown(); checkReleased(t, addr) }()
			require.Equal(t, int32(0), s.feeEstimator.LastKnownHeight())
			require.Empty(t, storedEstimate(t, db))
			require.NotNil(t, s.expiryIndex)
			require.Nil(t, s.rpcServer.cfg.ExpiryIndex)
			require.NotNil(t, s.rpcServer.cfg.CfIndex)
			require.NotZero(t, s.services&wire.SFNodeCF)
		})
	}
}

type startupCloseError struct {
	net.Listener
	failure error
}

func (l startupCloseError) Close() error {
	return errors.Join(l.failure, l.Listener.Close())
}

func TestNodeStartupRPCShutdown(t *testing.T) {
	db := startupDB(t)
	cfg.DisableListen = true
	cfg.RPCListeners = []string{"127.0.0.1:0", "127.0.0.1:0", "127.0.0.1:0"}
	s, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
	require.NoError(t, err)
	listeners := s.rpcServer.cfg.Listeners
	require.Len(t, listeners, 3)
	first, last := errors.New("first listener"), errors.New("last listener")
	listeners[0] = startupCloseError{listeners[0], first}
	listeners[2] = startupCloseError{listeners[2], last}
	// No Serve goroutines are needed for a constructor followed by a stop.
	err = s.Stop()
	s.WaitForShutdown()
	if !errors.Is(err, first) || !errors.Is(err, last) {
		t.Errorf("shutdown errors lost: %v", err)
	}
	for _, l := range listeners {
		checkReleased(t, l.Addr().String())
		_ = l.Close()
	}
	for name, ch := range map[string]<-chan struct{}{"server": s.quit, "notifications": s.rpcServer.ntfnMgr.quit} {
		select {
		case <-ch:
		default:
			t.Errorf("%s was not shut down", name)
		}
	}
	select {
	case <-s.rpcServer.quit:
	default:
		t.Error("rpc was not shut down")
	}
	// Repeated shutdown also reports both original listener failures.
	err = s.Stop()
	require.ErrorIs(t, err, first)
	require.ErrorIs(t, err, last)
}

type interruptedStartupDB struct {
	database.DB
	stop  chan struct{}
	cause error
}

func (db interruptedStartupDB) View(func(database.Tx) error) error {
	close(db.stop)
	return db.cause
}

// A stop can race a real startup error. The process must still report
// the failure, release the listeners and leave the DB available for retry.
func TestNodeStartupInterruptResult(t *testing.T) {
	failed := errors.New("startup read interrupted by I/O failure")
	corrupt := database.Error{ErrorCode: database.ErrCorruption, Description: "missing block file"}
	interrupted := expiryindex.ErrRebuildInterrupted
	for _, tc := range []struct {
		name        string
		cause, want error
	}{
		{"clean", nil, nil},
		{"wrapped", fmt.Errorf("catching up: %w", interrupted), nil},
		{"read", failed, failed},
		{"database", corrupt, corrupt},
		{"read-and-stop", errors.Join(interrupted, failed), failed},
		{"stop-and-close", fmt.Errorf("cleanup: %w", errors.Join(corrupt, interrupted)), corrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := startupDB(t)
			cfg.Listeners = []string{startupAddress(t)}
			stop := make(chan struct{})
			wrapped := db
			if tc.cause == nil {
				close(stop)
			} else {
				wrapped = interruptedStartupDB{db, stop, tc.cause}
			}
			ready := make(chan *server, 1)
			err := startNodeServer(wrapped, ready, stop)
			require.ErrorIs(t, err, tc.want)
			require.Empty(t, ready)
			checkReleased(t, cfg.Listeners[0])
			s, err := newServer(cfg.Listeners, nil, nil, db, activeNetParams.Params, nil)
			require.NoError(t, err)
			require.NoError(t, s.Stop())
			s.WaitForShutdown()
		})
	}
}

// A service manager may retry a node after another local process releases
// a port. Retain every bind error if nothing starts, and keep a working
// address when just one configured listener is temporarily unavailable.
func TestNodeStartupListenerRetry(t *testing.T) {
	for _, kind := range []string{"peer", "rpc"} {
		t.Run(kind, func(t *testing.T) {
			db := startupDB(t)
			saved := writeEstimate(t, db, 0)
			first, second := startupListener(t), startupListener(t)
			defer first.Close()
			defer second.Close()
			a, b := first.Addr().String(), second.Addr().String()
			peer := startupAddress(t)
			start := func() (*server, error) {
				addrs := []string{a, b}
				if kind == "rpc" {
					cfg.RPCListeners = addrs
					addrs = []string{peer}
				}
				return newServer(addrs, nil, nil, db, activeNetParams.Params, nil)
			}
			s, err := start()
			require.Nil(t, s)
			var op *net.OpError
			require.ErrorAs(t, err, &op)
			require.Equal(t, "listen", op.Op)
			require.ErrorContains(t, err, a)
			require.ErrorContains(t, err, b)
			require.Equal(t, saved, storedEstimate(t, db))
			if kind == "rpc" {
				checkReleased(t, peer)
			}

			for _, release := range []net.Listener{second, first} {
				require.NoError(t, release.Close())
				s, err := start()
				require.NoError(t, err)
				s.Start()
				err = s.Stop()
				s.WaitForShutdown()
				require.NoError(t, err)
				checkReleased(t, b)
			}
			checkReleased(t, a)
		})
	}
}

func TestNodeStartupRequiresPeerListener(t *testing.T) {
	db := startupDB(t)
	saved := writeEstimate(t, db, 0)
	for _, addrs := range [][]string{nil, {"127.0.0.1:0", "[::1"}} {
		s, err := newServer(addrs, nil, nil, db, activeNetParams.Params, nil)
		require.Error(t, err)
		require.Nil(t, s)
		require.Equal(t, saved, storedEstimate(t, db))
	}
}
