// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package connmgr

import (
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// An automatic replacement scheduled during an outage can become
// obsolete before the delay ends. It must not remove a working socket.
func TestDelayedReplacement(t *testing.T) {
	for _, event := range []string{"normal", "removed", "manual-retry", "stopped"} {
		t.Run(event, func(t *testing.T) {
			const delay = 60 * time.Millisecond
			var dials atomic.Int32
			replacement := make(chan struct{}, 2)
			connected := make(chan *ConnReq, 2)
			disconnected := make(chan *ConnReq, 2)
			cm, err := New(&Config{
				TargetOutbound: 1,
				RetryDuration:  delay,
				GetNewAddress: func() (net.Addr, error) {
					replacement <- struct{}{}
					return mockAddr{"tcp", "127.0.0.1:18599"}, nil
				},
				Dial: func(net.Addr) (net.Conn, error) {
					if dials.Add(1) == 1 {
						return nil, errors.New("network offline")
					}
					return new(trackedConn), nil
				},
				OnConnection:    func(c *ConnReq, _ net.Conn) { connected <- c },
				OnDisconnection: func(c *ConnReq) { disconnected <- c },
			})
			require.NoError(t, err)
			// Reserve the only outbound slot before starting. The first
			// failure then reaches the normal outage backoff threshold.
			cm.failedAttempts = maxFailedAttempts - 1
			first := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18600"}}
			done := make(chan struct{})
			go func() { cm.Connect(first); close(done) }()
			require.Eventually(t, func() bool { return first.ID() != 0 }, time.Second, time.Millisecond)
			cm.Start()
			t.Cleanup(func() { cm.Stop(); cm.Wait() })
			waitForConnEvent(t, done)
			require.Eventually(t, func() bool { return first.State() == ConnFailing }, time.Second, time.Millisecond)
			switch event {
			case "normal":
				waitForConnEvent(t, replacement)
				other := waitForConnEvent(t, connected)
				require.NotEqual(t, first.ID(), other.ID())
				require.Equal(t, ConnCanceled, first.State())
				return
			case "removed":
				cm.Remove(first.ID())
				require.Eventually(t, func() bool { return first.State() == ConnCanceled }, time.Second, time.Millisecond)
			case "manual-retry":
				cm.Connect(first)
				require.Same(t, first, waitForConnEvent(t, connected))
			case "stopped":
				cm.Stop()
				cm.Wait()
			}
			select {
			case <-disconnected:
				t.Fatal("expired replacement closed an established connection")
			case <-replacement:
				t.Fatal("expired replacement requested another address")
			case <-time.After(2 * delay):
			}
			if event == "manual-retry" {
				require.Equal(t, ConnEstablished, first.State())
				require.Equal(t, int32(2), dials.Load())
			} else {
				require.Equal(t, ConnCanceled, first.State())
				require.Equal(t, int32(1), dials.Load())
			}
		})
	}
}

// A timer can fire while another goroutine is scheduling or canceling
// a retry. Deliver the stale expiration explicitly without a timing race.
func TestSupersededRetry(t *testing.T) {
	for _, event := range []string{"new-timer", "connection", "cancel", "manual-dial"} {
		t.Run(event, func(t *testing.T) {
			cm, err := New(&Config{Dial: mockDialer})
			require.NoError(t, err)
			defer cm.Stop()
			c := &ConnReq{state: ConnFailing}
			defer c.updateState(ConnCanceled)
			cm.scheduleRetry(c, time.Hour, true)
			old := c.retry
			require.NotNil(t, old)
			switch event {
			case "new-timer":
				cm.scheduleRetry(c, time.Hour, false)
				require.NotSame(t, old, c.retry)
			case "connection":
				c.updateState(ConnEstablished)
			case "cancel":
				c.updateState(ConnCanceled)
			case "manual-dial":
				require.True(t, cm.beginDial(c))
				cm.scheduleRetry(c, time.Hour, true)
				require.Nil(t, c.retry)
			}
			before := c.State()
			require.False(t, old.take())
			require.False(t, old.timer.Stop(), "obsolete timer still running")
			require.Equal(t, before, c.State())
		})
	}
}
