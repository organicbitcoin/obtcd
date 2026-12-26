// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package cpuminer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHashRateIntervals(t *testing.T) {
	m := New(&Config{})
	m.started = true
	start := time.Unix(1_000_000, 0)
	ticks := make(chan time.Time)
	check := func() {
		t.Helper()
		m.speedMonitorQuit = make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.trackHashRate(start, ticks)
		}()
		defer func() {
			close(m.speedMonitorQuit)
			<-done
		}()

		// All channels are synchronous. Each query follows the update
		// above it without waiting for a real ten-second timer.
		require.Zero(t, m.HashesPerSecond())
		m.updateHashes <- 100
		m.updateHashes <- 300
		ticks <- start.Add(10 * time.Second)
		require.Equal(t, 40.0, m.HashesPerSecond())
		m.updateHashes <- 600
		ticks <- start.Add(20 * time.Second)
		require.Equal(t, 50.0, m.HashesPerSecond())

		// Two ticks were missed. 900 hashes in 30 seconds give a
		// sample of 30 per second, averaged with the previous 50.
		m.updateHashes <- 900
		ticks <- start.Add(20 * time.Second)
		require.Equal(t, 50.0, m.HashesPerSecond())
		ticks <- start.Add(50 * time.Second)
		require.Equal(t, 40.0, m.HashesPerSecond())
		ticks <- start.Add(60 * time.Second)
		require.Equal(t, 20.0, m.HashesPerSecond())
	}
	check()
	check() // Reusing the miner starts a fresh measurement interval.
}
