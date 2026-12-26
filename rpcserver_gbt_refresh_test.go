// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/txscript"
	"github.com/stretchr/testify/require"
)

type refreshSource struct {
	emptyRPCTxSource
	updated atomic.Int64
}

func (s *refreshSource) LastUpdated() time.Time {
	return time.Unix(0, s.updated.Load())
}

// An update during the regeneration interval may be the only update
// before the next block. Neither a second transaction nor another client
// request should be needed to wake long pollers.
func TestGBTEarlyMempoolUpdate(t *testing.T) {
	s := newPreviewRPC(t, 1, 0)
	source := new(refreshSource)
	g := mining.NewBlkTmplGenerator(&mining.Policy{BlockMaxWeight: defaultBlockMaxWeight},
		s.cfg.ChainParams, source, s.cfg.Chain, s.cfg.TimeSource,
		txscript.NewSigCache(100), txscript.NewHashCache(100))
	s.cfg.Generator = g
	state := newGbtWorkState(s.cfg.TimeSource)
	s.gbtValueState = state
	for _, before := range []bool{true, false} {
		state.Lock()
		require.NoError(t, state.updateBlockTemplate(s, true))
		// Move the template close to the ordinary one-minute deadline.
		deadline := time.Now().Add(250 * time.Millisecond)
		state.regenerateAt = deadline
		id := encodeTemplateID(state.prevHash, state.lastGenerated, true)
		state.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		t.Cleanup(cancel)
		update := func() {
			source.updated.Store(time.Now().UnixNano())
			state.NotifyMempoolTx(source.LastUpdated())
		}
		if before {
			update()
		}
		type response struct {
			result interface{}
			err    error
		}
		done := make(chan response, 1)
		go func() {
			result, err := handleGetBlockTemplateLongPoll(s, id, true, ctx.Done())
			done <- response{result, err}
		}()
		if !before {
			require.Eventually(t, func() bool {
				state.Lock()
				defer state.Unlock()
				return len(state.notifyMap) != 0
			}, time.Second, time.Millisecond)
			update()
		}
		got := <-done
		cancel()
		require.NoError(t, got.err)
		require.False(t, time.Now().Before(deadline))
		reply := got.result.(*btcjson.GetBlockTemplateResult)
		require.NotEqual(t, id, reply.LongPollID)
		require.NotNil(t, reply.SubmitOld)
		require.True(t, *reply.SubmitOld)
	}
}

func TestGBTUnchangedEmptySource(t *testing.T) {
	s := newPreviewRPC(t, 1, 0)
	state := newGbtWorkState(s.cfg.TimeSource)
	s.gbtValueState = state
	require.NoError(t, state.updateBlockTemplate(s, true))
	state.regenerateAt = time.Now().Add(-time.Second)
	id := encodeTemplateID(state.prevHash, state.lastGenerated, true)
	closed := make(chan struct{})
	close(closed)
	_, err := handleGetBlockTemplateLongPoll(s, id, true, closed)
	require.ErrorIs(t, err, ErrClientQuit)
	require.Equal(t, id, encodeTemplateID(state.prevHash, state.lastGenerated, true))
}

// A new template on the same parent must retire earlier work even when
// the clock now reads earlier than the previous generation timestamp.
func TestGBTGenerationClockRollback(t *testing.T) {
	s, _ := newLongPollRPC(t)
	for _, value := range []bool{true, false} {
		state := s.templateState(value)
		state.Lock()
		defer state.Unlock()
		require.NoError(t, state.updateBlockTemplate(s, value))
		previous := time.Now().Add(time.Hour)
		state.lastGenerated = previous
		parent := *state.prevHash
		wait := state.templateUpdateChan(&parent, previous.UnixNano())
		state.prevHash = nil // Force a refresh without changing the parent.
		start := time.Now()
		require.NoError(t, state.updateBlockTemplate(s, value))
		require.Equal(t, parent, *state.prevHash)
		select {
		case <-wait:
		default:
			t.Fatal("the previous generation still has a waiter")
		}
		require.Empty(t, state.notifyMap)
		work, err := state.blockTemplateResult(value, nil)
		require.NoError(t, err)
		_, generation, err := decodeTemplateID(work.LongPollID, value)
		require.NoError(t, err)
		require.Greater(t, generation, previous.UnixNano())
		interval := gbtRegenerateSeconds * time.Second
		require.False(t, state.regenerateAt.Before(start.Add(interval)))
		require.False(t, state.regenerateAt.After(time.Now().Add(interval)))
	}
}
