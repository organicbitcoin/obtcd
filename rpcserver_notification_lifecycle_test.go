// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Replacing an RPC service must detach its callbacks while the shared
// chain can continue notifying the new service in both template modes.
func TestRPCNotificationLifetime(t *testing.T) {
	saved := cfg
	cfg = &config{ObtcRegTest: true}
	t.Cleanup(func() { cfg = saved })
	fixture := newPreviewRPC(t, 3, 0)
	chain := fixture.cfg.Chain
	tip := chain.BestSnapshot().Hash
	attach := func(start bool) *rpcServer {
		t.Helper()
		s, err := newRPCServer(&fixture.cfg)
		require.NoError(t, err)
		if start {
			s.Start()
		}
		t.Cleanup(func() { require.NoError(t, s.Stop()) })
		return s
	}
	watch := func(s *rpcServer, value bool) <-chan struct{} {
		state := s.templateState(value)
		state.Lock()
		defer state.Unlock()
		return state.templateUpdateChan(&tip, 1)
	}
	first, unused := attach(true), attach(false)
	require.NoError(t, first.Stop())
	require.NoError(t, unused.Stop())
	second := attach(true)
	// Register markers after Stop to distinguish new activity from
	// notifications which may have already been in flight.
	old := []<-chan struct{}{watch(first, true), watch(unused, false)}
	live := []<-chan struct{}{watch(second, true), watch(second, false)}
	require.NoError(t, chain.InvalidateBlock(&tip))
	for _, ch := range live {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("live RPC missed the new tip")
		}
	}
	select {
	case <-old[0]:
		t.Fatal("stopped RPC processed a tip change")
	case <-old[1]:
		t.Fatal("abandoned RPC processed a tip change")
	case <-time.After(20 * time.Millisecond):
	}
}
