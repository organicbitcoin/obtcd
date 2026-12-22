// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestScheduleAfterShutdown(t *testing.T) {
	s := newHandoffServer(t)
	require.NoError(t, s.Stop())
	s.ScheduleShutdown(time.Hour)
	require.False(t, s.shutdownSched, "scheduled a new timer after shutdown")
}

func TestScheduleShutdownConcurrent(t *testing.T) {
	s := newHandoffServer(t)
	// The first request owns the deadline. None of the later requests
	// may replace it or leave a second timer behind.
	s.ScheduleShutdown(time.Hour)
	var attempts sync.WaitGroup
	for range 32 {
		attempts.Add(1)
		go func() {
			defer attempts.Done()
			s.ScheduleShutdown(0)
		}()
	}
	attempts.Wait()
	require.True(t, s.shutdownSched)
	select {
	case <-s.quit:
		t.Fatal("duplicate request changed the deadline")
	default:
	}
	require.NoError(t, s.Stop())
	s.WaitForShutdown()
}

func TestShutdownWarningIntervals(t *testing.T) {
	for _, test := range []struct {
		remaining, tick, next time.Duration
	}{
		{5 * time.Second, time.Second, 5 * time.Second},
		{15 * time.Second, 5 * time.Second, 15 * time.Second},
		{time.Minute, 15 * time.Second, time.Minute},
		{5 * time.Minute, time.Minute, 5 * time.Minute},
		{15 * time.Minute, 5 * time.Minute, 15 * time.Minute},
		{time.Hour, 15 * time.Minute, time.Hour},
	} {
		require.Equal(t, test.tick, dynamicTickDuration(test.remaining))
		require.Equal(t, test.next, dynamicTickDuration(test.remaining+time.Nanosecond))
	}
}

func TestScheduledShutdownDeadline(t *testing.T) {
	for _, delay := range []time.Duration{-time.Second, 0, 1200 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			s := newHandoffServer(t)
			start := time.Now()
			s.ScheduleShutdown(delay)
			select {
			case <-s.quit:
				require.GreaterOrEqual(t, time.Since(start), delay)
			case <-time.After(5 * time.Second):
				t.Fatal("shutdown deadline missed")
			}
			s.WaitForShutdown()
			require.NoError(t, s.Stop())
		})
	}
}

func TestShutdownRacingSchedule(t *testing.T) {
	s := newHandoffServer(t)
	begin := make(chan struct{})
	var attempts sync.WaitGroup
	for i := range 16 {
		attempts.Add(1)
		go func() {
			defer attempts.Done()
			<-begin
			s.ScheduleShutdown(time.Duration(i%2) * time.Hour)
		}()
	}
	stopped := make(chan error, 1)
	go func() { <-begin; stopped <- s.Stop() }()
	close(begin)
	attempts.Wait()
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("scheduled worker and shutdown waited for each other")
	}
	s.WaitForShutdown()
}
