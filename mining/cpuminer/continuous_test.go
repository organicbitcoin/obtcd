// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package cpuminer

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/stretchr/testify/require"
)

func TestStartWithoutWorkers(t *testing.T) {
	m := New(&Config{ConnectedCount: func() int32 { return 0 }})
	defer m.Stop()
	m.SetNumWorkers(0)
	m.Start()
	require.False(t, m.IsMining(), "zero workers cannot mine")
	require.Zero(t, m.NumWorkers())
	require.Zero(t, m.HashesPerSecond())
	m.SetNumWorkers(1)
	m.Start()
	require.True(t, m.IsMining())
	m.SetNumWorkers(0)
	m.Start()
	require.False(t, m.IsMining())
}

// Stop must interrupt the one-second readiness wait. Synchronize on the
// readiness callback so startup and block fixture creation are not timed.
func TestMiningStopDuringReadiness(t *testing.T) {
	for _, reason := range []string{"no peers", "syncing"} {
		t.Run(reason, func(t *testing.T) {
			h := setupMinerHarness(t, 1)
			defer h.cleanup()
			m := newTestMiner(h)
			m.SetNumWorkers(1)
			defer m.Stop()

			entered := make(chan struct{})
			notify := sync.OnceFunc(func() { close(entered) })
			var submissions atomic.Int32
			m.cfg.ProcessBlock = func(*btcutil.Block, blockchain.BehaviorFlags) (bool, error) {
				submissions.Add(1)
				return false, errors.New("unexpected submission")
			}
			if reason == "no peers" {
				m.cfg.ConnectedCount = func() int32 {
					notify()
					return 0
				}
			} else {
				m.cfg.IsCurrent = func() bool {
					notify()
					return false
				}
			}
			m.Start()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("worker never checked readiness")
			}
			start := time.Now()
			if reason == "no peers" {
				m.Stop()
			} else {
				m.SetNumWorkers(0)
			}
			require.Less(t, time.Since(start), 900*time.Millisecond)
			require.False(t, m.IsMining())
			require.Zero(t, submissions.Load())
		})
	}
}

func TestContinuousMiningRetries(t *testing.T) {
	h := setupMinerHarness(t, 1)
	defer h.cleanup()
	m := newTestMiner(h)
	startSpeedMonitor(t, m)
	quit := make(chan struct{})
	stop := sync.OnceFunc(func() { close(quit) })
	defer stop()

	// A rejected candidate and an orphan must not terminate the worker.
	// Stop on the first real acceptance before it builds a fourth block.
	var calls int
	var accepted *btcutil.Block
	var failure error
	m.cfg.ProcessBlock = func(block *btcutil.Block, flags blockchain.BehaviorFlags) (bool, error) {
		calls++
		switch calls {
		case 1:
			return false, blockchain.RuleError{Description: "rejected"}
		case 2:
			return true, nil
		}
		defer stop()
		main, orphan, err := h.chain.ProcessBlock(block, flags)
		failure = err
		if main && !orphan && err == nil {
			accepted = block
		}
		return orphan, err
	}

	m.workerWg.Add(1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.generateBlocks(quit)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		stop()
		m.workerWg.Wait()
		t.Fatal("worker never accepted a block")
	}
	require.Equal(t, 3, calls)
	require.NoError(t, failure)
	require.NotNil(t, accepted)
	best := h.chain.BestSnapshot()
	require.EqualValues(t, 2, best.Height)
	require.Equal(t, *accepted.Hash(), best.Hash)
}

// A transient expiry snapshot error must leave the tip untouched and retry
// on the next readiness interval, without spinning on the unavailable index.
func TestContinuousTemplateRecovery(t *testing.T) {
	h := setupMinerHarness(t, 109)
	defer h.cleanup()
	failure := errors.New("temporary snapshot error")
	h.generator.SetExpiryCommitmentSource(&failOnceSnapshot{h.reapIndex, failure})
	m := newTestMiner(h)
	m.SetNumWorkers(1)
	defer m.Stop()

	// Only the worker accesses this state until Stop joins it.
	var attempts []time.Time
	var accepted bool
	var submitErr error
	finished := make(chan struct{})
	m.cfg.ConnectedCount = func() int32 {
		select {
		case <-finished:
			return 0
		default:
			attempts = append(attempts, time.Now())
			return 1
		}
	}
	m.cfg.ProcessBlock = func(block *btcutil.Block, flags blockchain.BehaviorFlags) (bool, error) {
		main, orphan, err := h.chain.ProcessBlock(block, flags)
		accepted = main && !orphan
		submitErr = err
		close(finished)
		return orphan, err
	}
	m.Start()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("continuous miner did not recover from a template failure")
	}
	m.Stop()
	require.NoError(t, submitErr)
	require.True(t, accepted)
	require.EqualValues(t, 110, h.chain.BestSnapshot().Height)
	require.Len(t, attempts, 2)
	require.GreaterOrEqual(t, attempts[1].Sub(attempts[0]), time.Second)
}
