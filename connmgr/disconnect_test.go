// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package connmgr

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func waitForConnEvent[T any](t *testing.T, events <-chan T) T {
	t.Helper()
	select {
	case v := <-events:
		return v
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %T", new(T))
		var zero T
		return zero
	}
}

// A one-shot connection can end with or without a free outbound slot.
// Only an explicit reconnect or a permanent connection should retry the
// same request. The disconnection callback must see that decision.
func TestDisconnectDisposition(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		full, permanent, trigger, remove bool
		retry                            bool
	}{
		{"vacancy", false, false, false, false, false},
		{"full", true, false, false, false, false},
		{"permanent", true, true, false, false, true},
		{"forced", false, false, true, false, true},
		{"forced-full", true, false, true, false, true},
		{"remove", true, true, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			established := make(chan *ConnReq, 4)
			disconnected := make(chan ConnState, 2)
			dialing := make(chan struct{}, 1)
			retry := make(chan struct{})
			addr := mockAddr{"tcp", "127.0.0.1:18590"}
			original := &ConnReq{Addr: addr, Permanent: tc.permanent}
			var attempts atomic.Int32
			cm, err := New(&Config{
				TargetOutbound: 1,
				RetryDuration:  time.Millisecond,
				Dial: func(dst net.Addr) (net.Conn, error) {
					if dst == addr && attempts.Add(1) > 1 {
						dialing <- struct{}{}
						<-retry
					}
					return mockDialer(dst)
				},
				OnConnection:    func(c *ConnReq, _ net.Conn) { established <- c },
				OnDisconnection: func(c *ConnReq) { disconnected <- c.State() },
			})
			require.NoError(t, err)
			cm.Start()
			t.Cleanup(func() { cm.Stop(); cm.Wait() })
			release := sync.OnceFunc(func() { close(retry) })
			t.Cleanup(release)
			cm.Connect(original)
			require.Same(t, original, waitForConnEvent(t, established))
			if tc.full {
				spare := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18591"}}
				cm.Connect(spare)
				require.Same(t, spare, waitForConnEvent(t, established))
			}
			id := original.ID()
			switch {
			case tc.remove:
				cm.Remove(id)
			case tc.trigger:
				cm.Disconnect(id, WithTriggerReconnect())
			default:
				cm.Disconnect(id)
			}
			observed := waitForConnEvent(t, disconnected)
			if !tc.retry {
				require.Equal(t, ConnDisconnected, observed)
				require.Equal(t, ConnDisconnected, original.State())
				require.Equal(t, int32(1), attempts.Load())
				return
			}
			require.Equal(t, ConnPending, observed)
			waitForConnEvent(t, dialing)
			require.Equal(t, ConnPending, original.State())
			release()
			require.Same(t, original, waitForConnEvent(t, established))
			require.Equal(t, id, original.ID())
			require.Equal(t, ConnEstablished, original.State())
			require.Equal(t, int32(2), attempts.Load())
		})
	}
}

// Replacing an automatic peer creates a distinct request. Its success
// must not change the final state seen by the old connection's caller.
func TestDisconnectReplacement(t *testing.T) {
	connected := make(chan *ConnReq, 3)
	disconnected := make(chan ConnState, 2)
	cm, err := New(&Config{
		TargetOutbound: 1,
		GetNewAddress: func() (net.Addr, error) {
			return mockAddr{"tcp", "127.0.0.1:18592"}, nil
		},
		Dial:            mockDialer,
		OnConnection:    func(c *ConnReq, _ net.Conn) { connected <- c },
		OnDisconnection: func(c *ConnReq) { disconnected <- c.State() },
	})
	require.NoError(t, err)
	cm.Start()
	t.Cleanup(func() { cm.Stop(); cm.Wait() })
	first := waitForConnEvent(t, connected)
	cm.Disconnect(first.ID())
	observed := waitForConnEvent(t, disconnected)
	other := waitForConnEvent(t, connected)
	require.NotEqual(t, first.ID(), other.ID())
	require.Equal(t, ConnDisconnected, observed)
	require.Equal(t, ConnDisconnected, first.State())
	require.Equal(t, ConnEstablished, other.State())
	cm.Remove(other.ID())
	require.Equal(t, ConnDisconnected, waitForConnEvent(t, disconnected))
}
