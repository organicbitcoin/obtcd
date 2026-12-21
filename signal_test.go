// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestInterruptListenerLifecycle(t *testing.T) {
	old := shutdownRequestChannel
	shutdownRequestChannel = make(chan struct{})
	defer func() { shutdownRequestChannel = old }()
	for _, requests := range []int{0, 1, 3, 0} {
		interrupt, stop := interruptListener()
		t.Cleanup(stop)
		require.False(t, interruptRequested(interrupt))
		for range requests {
			select {
			case shutdownRequestChannel <- struct{}{}:
			case <-time.After(5 * time.Second):
				t.Fatal("listener stopped accepting shutdown requests")
			}
			select {
			case <-interrupt:
			case <-time.After(5 * time.Second):
				t.Fatal("request did not initiate shutdown")
			}
		}

		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() { defer wg.Done(); stop() }()
		}
		wg.Wait()
		require.Equal(t, requests != 0, interruptRequested(interrupt))
		select {
		case shutdownRequestChannel <- struct{}{}:
			t.Fatal("stale listener consumed a request for the next node")
		default:
		}
	}
}
