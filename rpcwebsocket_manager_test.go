// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNotificationManagerRepeatedShutdown(t *testing.T) {
	m := newWsNotificationManager(&rpcServer{})
	m.Shutdown()
	require.NotPanics(t, m.Shutdown)
	m.Start()
	m.WaitForShutdown()
	require.Zero(t, m.NumClients())
	// No worker should have started to own or close the output.
	select {
	case <-m.notificationMsgs:
		t.Fatal("started queue after shutdown")
	default:
	}
}

func TestNotificationManagerConcurrentLifecycle(t *testing.T) {
	for _, initial := range []bool{false, true} {
		m := newWsNotificationManager(&rpcServer{})
		if initial {
			m.Start()
			require.Zero(t, m.NumClients())
		}
		var workers sync.WaitGroup
		begin := make(chan struct{})
		for range 8 {
			workers.Add(2)
			go func() { defer workers.Done(); <-begin; m.Start() }()
			go func() { defer workers.Done(); <-begin; m.Shutdown(); m.WaitForShutdown() }()
		}
		close(begin)
		finished := make(chan struct{})
		go func() { workers.Wait(); close(finished) }()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("notification workers did not finish")
		}
		require.Zero(t, m.NumClients())
		if initial {
			_, ok := <-m.notificationMsgs
			require.False(t, ok)
		}
	}
}
