// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

func shutdownTestManager(t *testing.T, queueSize int) *SyncManager {
	t.Helper()
	sm := newTestSyncManager(t, &chaincfg.ObtcRegTestParams)
	sm.msgChan = make(chan interface{}, queueSize)
	sm.quit = make(chan struct{})
	return sm
}

func TestProcessBlockSingleReply(t *testing.T) {
	sm := shutdownTestManager(t, 4)
	sm.Start()
	t.Cleanup(func() { require.NoError(t, sm.Stop()) })
	replies := make(chan processBlockResponse, 2)
	sm.msgChan <- processBlockMsg{
		block: btcutil.NewBlock(sm.chainParams.GenesisBlock.Copy()),
		reply: replies,
	}
	// A second request is a barrier for the first handler.
	require.Zero(t, sm.SyncPeerID())
	require.Len(t, replies, 1)
	require.Error(t, (<-replies).err)
}

func TestPauseBufferedQueue(t *testing.T) {
	for _, stop := range []bool{false, true} {
		name := "resume"
		if stop {
			name = "shutdown"
		}
		t.Run(name, func(t *testing.T) {
			sm := shutdownTestManager(t, 3)
			sm.Start()
			t.Cleanup(func() { require.NoError(t, sm.Stop()) })
			first := sm.Pause()
			// A request between the pauses must be processed before the
			// second caller can safely read the chain tip and register.
			before := make(chan int32, 1)
			sm.enqueue(getSyncPeerMsg{reply: before})
			paused := make(chan chan<- struct{}, 1)
			go func() { paused <- sm.Pause() }()
			require.Eventually(t, func() bool {
				return len(sm.msgChan) == 2
			}, time.Second, time.Millisecond)
			select {
			case second := <-paused:
				close(second)
				close(first)
				t.Fatal("buffered Pause returned while the first caller still held the pause")
			case <-time.After(25 * time.Millisecond):
			}
			if stop {
				require.NoError(t, sm.Stop())
			}
			close(first)
			select {
			case second := <-paused:
				defer close(second)
			case <-time.After(2 * time.Second):
				t.Fatal("queued Pause did not return")
			}
			require.Len(t, before, 1)
			if !stop {
				after := make(chan int32, 1)
				sm.enqueue(getSyncPeerMsg{reply: after})
				require.Len(t, sm.msgChan, 1)
				require.Empty(t, after)
			}
		})
	}
}

func TestStopWhilePaused(t *testing.T) {
	sm := shutdownTestManager(t, 0)
	sm.Start()
	resume := sm.Pause()
	stopped := make(chan error, 1)
	go func() { stopped <- sm.Stop() }()
	select {
	case err := <-stopped:
		close(resume)
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		close(resume)
		<-stopped
		t.Fatal("Stop waited for an outstanding pause")
	}
}

func TestStopCompletesPendingRequests(t *testing.T) {
	// Fill the queue before Start, with each kind of pending reply.
	sm := shutdownTestManager(t, 5)
	txDone, blockDone := make(chan struct{}, 2), make(chan struct{}, 2)
	sm.QueueTx(nil, nil, txDone)
	sm.QueueBlock(nil, nil, blockDone)
	peer := make(chan int32, 2)
	current := make(chan bool, 2)
	block := make(chan processBlockResponse, 2)
	sm.enqueue(getSyncPeerMsg{reply: peer})
	sm.enqueue(isCurrentMsg{reply: current})
	sm.enqueue(processBlockMsg{reply: block})
	require.Len(t, sm.msgChan, cap(sm.msgChan))
	checkShutdownRequests(t, sm)
	require.Len(t, txDone, 1)
	require.Len(t, blockDone, 1)
	require.Len(t, peer, 1)
	require.Len(t, current, 1)
	require.Len(t, block, 1)
	require.Zero(t, <-peer)
	require.False(t, <-current)
	require.ErrorIs(t, (<-block).err, ErrShutdown)

	// A late Start or another Stop cannot revive a stopped handler.
	sm.Start()
	require.Zero(t, sm.started)
	checkShutdownRequests(t, sm)
}

func checkShutdownRequests(t *testing.T, sm *SyncManager) {
	t.Helper()
	var wg sync.WaitGroup
	ready := make(chan struct{}, 16)
	for i := 0; i < cap(ready); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ready <- struct{}{}
			if sm.SyncPeerID() != 0 || sm.IsCurrent() {
				t.Error("shutdown returned an active peer")
			}
			isOrphan, err := sm.ProcessBlock(nil, 0)
			if isOrphan || err != ErrShutdown {
				t.Errorf("shutdown ProcessBlock = (%t, %v)", isOrphan, err)
			}
			close(sm.Pause())
			sm.QueueInv(nil, nil)
			sm.QueueNotFound(nil, nil)
			sm.QueueHeaders(nil, nil)
			sm.NewPeer(nil)
			sm.DonePeer(nil)
			done := make(chan struct{}, 3)
			sm.QueueTx(nil, nil, done)
			sm.QueueBlock(nil, nil, done)
			if len(done) != 2 {
				t.Errorf("expected 2 completions, got %d", len(done))
			}
		}()
	}
	for i := 0; i < cap(ready); i++ {
		<-ready
	}
	finished := make(chan error, 1)
	go func() {
		err := sm.Stop()
		wg.Wait()
		finished <- err
	}()
	select {
	case err := <-finished:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown left requests blocked")
	}
}

func TestStopUnblocksBackpressure(t *testing.T) {
	sm := shutdownTestManager(t, 0)
	sm.Start()
	// The zero-capacity queue guarantees that the handler has received
	// the pause before the other requests start.
	defer close(sm.Pause())
	checkShutdownRequests(t, sm)
}

func TestStartStopConcurrent(t *testing.T) {
	sm := shutdownTestManager(t, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			sm.Start()
			if err := sm.Stop(); err != nil {
				t.Error(err)
			}
		}()
	}
	close(start)
	require.NoError(t, sm.Stop())
	wg.Wait()
	require.False(t, sm.IsCurrent())
	require.Zero(t, sm.SyncPeerID())
}

// A caller that does not need completion can omit the channel. A later
// request must still reach the handler, and cancellation must never wait
// on a nil receiver.
func TestOptionalPeerCompletions(t *testing.T) {
	for _, stage := range []string{"running", "before start", "after stop"} {
		for _, kind := range []string{"tx", "block"} {
			t.Run(stage+"/"+kind, func(t *testing.T) {
				sm := shutdownTestManager(t, 2)
				finished := make(chan error, 1)
				go func() {
					switch stage {
					case "running":
						sm.Start()
					case "after stop":
						if err := sm.Stop(); err != nil {
							finished <- err
							return
						}
					}
					// The unknown peer paths still complete every message.
					if kind == "tx" {
						sm.QueueTx(nil, nil, nil)
					} else {
						sm.QueueBlock(nil, nil, nil)
					}
					if stage == "running" {
						sm.SyncPeerID()
					}
					finished <- sm.Stop()
				}()
				select {
				case err := <-finished:
					require.NoError(t, err)
				case <-time.After(2 * time.Second):
					t.Fatal("omitted completion blocked sync work")
				}
			})
		}
	}
}
