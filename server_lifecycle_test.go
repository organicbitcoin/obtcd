// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Fail just one estimator operation, leaving all chain and index I/O in
// the real ffldb transaction. Delete and Put failures must roll back.
type estimateFaultDB struct {
	database.DB
	operation string
	err       error
}

type estimateFaultTx struct {
	database.Tx
	db   *estimateFaultDB
	read bool
}

func (tx *estimateFaultTx) Metadata() database.Bucket {
	return estimateFaultBucket{tx.Tx.Metadata(), tx}
}

type estimateBucket = database.Bucket

type estimateFaultBucket struct {
	estimateBucket
	tx *estimateFaultTx
}

func (b estimateFaultBucket) Get(key []byte) []byte {
	if bytes.Equal(key, mempool.EstimateFeeDatabaseKey) {
		b.tx.read = true
	}
	return b.estimateBucket.Get(key)
}
func (b estimateFaultBucket) Put(key, value []byte) error {
	if b.tx.db.operation == "put" && bytes.Equal(key, mempool.EstimateFeeDatabaseKey) {
		return b.tx.db.err
	}
	return b.estimateBucket.Put(key, value)
}
func (b estimateFaultBucket) Delete(key []byte) error {
	if b.tx.db.operation == "delete" && bytes.Equal(key, mempool.EstimateFeeDatabaseKey) {
		return b.tx.db.err
	}
	return b.estimateBucket.Delete(key)
}
func (db *estimateFaultDB) View(fn func(database.Tx) error) error {
	return db.DB.View(func(tx database.Tx) error {
		wrap := &estimateFaultTx{Tx: tx, db: db}
		if err := fn(wrap); err != nil {
			return err
		}
		if db.operation == "read" && wrap.read {
			return db.err
		}
		return nil
	})
}
func (db *estimateFaultDB) Update(fn func(database.Tx) error) error {
	return db.DB.Update(func(tx database.Tx) error {
		return fn(&estimateFaultTx{Tx: tx, db: db})
	})
}

func TestNodeStartupEstimatorErrors(t *testing.T) {
	for _, op := range []string{"read", "delete", "put"} {
		t.Run(op, func(t *testing.T) {
			db := startupDB(t)
			saved := writeEstimate(t, db, 0)
			faulty := &estimateFaultDB{db, op, errors.New("estimator " + op)}
			p2p, rpc := startupAddress(t), startupAddress(t)
			cfg.RPCListeners = []string{rpc}
			s, err := newServer([]string{p2p}, nil, nil, faulty, activeNetParams.Params, nil)
			if op == "put" {
				require.NoError(t, err)
				require.Empty(t, storedEstimate(t, db))
				s.Start()
				require.ErrorIs(t, s.Stop(), faulty.err)
				s.WaitForShutdown()
				require.Empty(t, storedEstimate(t, db))
			} else {
				require.ErrorIs(t, err, faulty.err)
				require.Nil(t, s)
				require.Equal(t, saved, storedEstimate(t, db))
			}
			checkReleased(t, p2p)
			checkReleased(t, rpc)
		})
	}
}

func TestNodeStartupEstimatorFallback(t *testing.T) {
	for _, state := range []string{"missing", "invalid", "other height", "current"} {
		t.Run(state, func(t *testing.T) {
			db := startupDB(t)
			switch state {
			case "invalid":
				require.NoError(t, db.Update(func(tx database.Tx) error {
					return tx.Metadata().Put(mempool.EstimateFeeDatabaseKey, []byte{1, 2, 3})
				}))
			case "other height":
				writeEstimate(t, db, 3)
			case "current":
				writeEstimate(t, db, 0)
			}
			cfg.DisableRPC = true
			cfg.DisableListen = true
			cfg.NoCFilters = true
			cfg.NoPeerBloomFilters = true
			cfg.V2Transport = true
			s, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
			require.NoError(t, err)
			s.Start()
			s.Start()
			defer func() { require.NoError(t, s.Stop()); s.WaitForShutdown() }()
			require.Nil(t, s.rpcServer)
			require.Empty(t, storedEstimate(t, db))
			require.Nil(t, s.cfIndex)
			require.Zero(t, s.services&(wire.SFNodeCF|wire.SFNodeBloom))
			require.NotZero(t, s.services&wire.SFNodeP2PV2)
			require.NotNil(t, s.expiryIndex)
			if state == "current" {
				require.Equal(t, int32(0), s.feeEstimator.LastKnownHeight())
			} else {
				require.Equal(t, mempool.NewFeeEstimator(2, 1).LastKnownHeight(), s.feeEstimator.LastKnownHeight())
			}
			require.NoError(t, s.Stop())
			s.WaitForShutdown()
			restored, err := mempool.RestoreFeeEstimator(storedEstimate(t, db))
			require.NoError(t, err)
			require.Equal(t, s.feeEstimator.LastKnownHeight(), restored.LastKnownHeight())
		})
	}
}

func TestNodeStartupShutdownRequest(t *testing.T) {
	for _, test := range []string{"before start", "blocked forward", "no request", "scheduled", "stop before start"} {
		t.Run(test, func(t *testing.T) {
			db := startupDB(t)
			old := shutdownRequestChannel
			shutdownRequestChannel = make(chan struct{})
			t.Cleanup(func() { shutdownRequestChannel = old })
			p2p := startupAddress(t)
			cfg.ExpiryIndex = true
			cfg.AddrIndex = true
			s, err := newServer([]string{p2p}, nil, nil, db, activeNetParams.Params, nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Stop()); s.WaitForShutdown() }()
			require.NotNil(t, s.rpcServer.cfg.ExpiryIndex)
			require.NotNil(t, s.rpcServer.cfg.AddrIndex)
			require.NotNil(t, s.rpcServer.cfg.TxIndex)
			rpc := s.rpcServer.cfg.Listeners[0].Addr().String()
			if test == "stop before start" {
				require.NoError(t, s.Stop())
				s.Start()
				require.Zero(t, s.startupTime)
			} else {
				if test == "before start" {
					for range 2 {
						_, err := handleStop(s.rpcServer, nil, nil)
						require.NoError(t, err)
					}
					require.Len(t, s.rpcServer.requestProcessShutdown, 1)
				}
				s.Start()
				switch test {
				case "before start":
					select {
					case <-shutdownRequestChannel:
					case <-time.After(5 * time.Second):
						t.Fatal("shutdown request was lost")
					}
				case "blocked forward":
					_, err := handleStop(s.rpcServer, nil, nil)
					require.NoError(t, err)
					require.Eventually(t, func() bool { return len(s.rpcServer.requestProcessShutdown) == 0 }, 5*time.Second, time.Millisecond)
				case "scheduled":
					s.ScheduleShutdown(0)
					s.ScheduleShutdown(time.Hour)
					select {
					case <-s.quit:
					case <-time.After(5 * time.Second):
						t.Fatal("scheduled shutdown was lost")
					}
					s.WaitForShutdown()
					require.NotEmpty(t, storedEstimate(t, db), "wait returned before the estimator snapshot")
				case "no request":
					s.ScheduleShutdown(time.Hour)
				}
			}
			require.NoError(t, s.Stop())
			s.WaitForShutdown()
			checkReleased(t, p2p)
			checkReleased(t, rpc)
		})
	}
}

func TestNodeStartupConcurrentStop(t *testing.T) {
	db := startupDB(t)
	addr := startupAddress(t)
	s, err := newServer([]string{addr}, nil, nil, db, activeNetParams.Params, nil)
	require.NoError(t, err)
	rpc := s.rpcServer.cfg.Listeners[0].Addr().String()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	begin := make(chan struct{})
	for range 8 {
		wg.Add(2)
		go func() { defer wg.Done(); <-begin; s.Start() }()
		go func() { defer wg.Done(); <-begin; errs <- s.Stop() }()
	}
	close(begin)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	s.WaitForShutdown()
	require.NotEmpty(t, storedEstimate(t, db))
	checkReleased(t, addr)
	checkReleased(t, rpc)
}
