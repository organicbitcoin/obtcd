// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/stretchr/testify/require"
)

// Queue real block requests interleaved with pauses before the handler starts.
// A duplicate genesis block has a distinct result from a cancelled request.
func TestPauseOrderedHandoff(t *testing.T) {
	const count = 4
	for _, tc := range []struct {
		name      string
		processed int
	}{
		{"stop before start", 0},
		{"stop during handoff", 2},
		{"resume all", count},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := shutdownTestManager(t, 2*count)
			t.Cleanup(func() { require.NoError(t, sm.Stop()) })
			var replies [count]chan processBlockResponse
			var pauses [count]chan chan<- struct{}
			for i := range count {
				replies[i] = make(chan processBlockResponse, 2)
				sm.enqueue(processBlockMsg{
					block: btcutil.NewBlock(sm.chainParams.GenesisBlock.Copy()),
					reply: replies[i],
				})
				pauses[i] = make(chan chan<- struct{}, 1)
				go func() { pauses[i] <- sm.Pause() }()
				// Observe each enqueue before launching the next caller.
				require.Eventually(t, func() bool {
					return len(sm.msgChan) == 2*(i+1)
				}, 2*time.Second, time.Millisecond)
			}
			for _, ready := range pauses {
				require.Empty(t, ready)
			}

			if tc.processed != 0 {
				sm.Start()
			}
			var held chan<- struct{}
			for i, ready := range pauses {
				if i == tc.processed {
					// Stop must release all remaining callers, even if the
					// current owner has not yet given up its pause.
					require.NoError(t, sm.Stop())
				}
				if held != nil {
					close(held)
				}
				select {
				case held = <-ready:
					require.NotNil(t, held)
				case <-time.After(2 * time.Second):
					t.Fatalf("pause %d never returned", i)
				}
				require.Len(t, replies[i], 1)
				result := <-replies[i]
				require.False(t, result.isOrphan)
				if i >= tc.processed {
					require.ErrorIs(t, result.err, ErrShutdown)
					continue
				}
				var ruleErr blockchain.RuleError
				require.ErrorAs(t, result.err, &ruleErr)
				require.Equal(t, blockchain.ErrDuplicateBlock, ruleErr.ErrorCode)
				// No later request may overtake this pause.
				require.Len(t, sm.msgChan, 2*(count-i-1))
				for j := i + 1; j < count; j++ {
					require.Empty(t, replies[j])
					require.Empty(t, pauses[j])
				}
			}
			close(held)
			require.NoError(t, sm.Stop())
			require.Empty(t, sm.msgChan)
			for _, reply := range replies {
				require.Empty(t, reply)
			}
		})
	}
}

// Stop has to drain the buffered pause and also unblock senders that could
// not enter the queue. Neither owner should need to resume the handler first.
func TestPauseFullQueueShutdown(t *testing.T) {
	sm := shutdownTestManager(t, 1)
	sm.Start()
	t.Cleanup(func() { require.NoError(t, sm.Stop()) })
	defer close(sm.Pause())
	queued := make(chan chan<- struct{}, 1)
	go func() { queued <- sm.Pause() }()
	require.Eventually(t, func() bool {
		return len(sm.msgChan) == cap(sm.msgChan)
	}, 2*time.Second, time.Millisecond)
	require.Empty(t, queued)

	checkShutdownRequests(t, sm)
	select {
	case resume := <-queued:
		close(resume)
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not release the buffered pause")
	}
	require.Empty(t, sm.msgChan)
}
