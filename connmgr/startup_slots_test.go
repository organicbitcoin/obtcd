// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package connmgr

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// IDs are monotonic even when a pending target is withdrawn. Only live
// targets should reduce the number of automatic requests made at Start.
func TestStartupOutboundSlots(t *testing.T) {
	manual := mockAddr{"tcp", "127.0.0.1:18555"}
	automatic := mockAddr{"tcp", "127.0.0.1:18556"}
	connected := make(chan *ConnReq, 6)
	var lookups atomic.Int32
	cm, err := New(&Config{
		TargetOutbound: 2,
		GetNewAddress: func() (net.Addr, error) {
			lookups.Add(1)
			return automatic, nil
		},
		Dial:         mockDialer,
		OnConnection: func(c *ConnReq, _ net.Conn) { connected <- c },
	})
	require.NoError(t, err)
	t.Cleanup(func() { cm.Stop(); cm.Wait() })
	removed, live := &ConnReq{Addr: manual, Permanent: true}, &ConnReq{Addr: manual, Permanent: true}
	for _, c := range []*ConnReq{removed, live} {
		go cm.Connect(c)
		require.Eventually(t, func() bool { return c.ID() != 0 }, time.Second, time.Millisecond)
	}
	require.NotEqual(t, removed.ID(), live.ID())
	cm.RemoveRequest(removed)
	cm.RemoveRequest(removed)
	cm.Start()
	a := waitForConnEvent(t, connected)
	b := waitForConnEvent(t, connected)
	if a == live {
		a, b = b, a
	}
	require.Same(t, live, b)
	require.Equal(t, automatic, a.Addr)
	require.Greater(t, a.ID(), live.ID())
	require.Equal(t, ConnCanceled, removed.State())
	require.Equal(t, int32(1), lookups.Load())
}

func TestWithdrawBeforeStartup(t *testing.T) {
	cm, err := New(&Config{Dial: mockDialer})
	require.NoError(t, err)
	t.Cleanup(func() { cm.Stop(); cm.Wait() })
	c := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18555"}}
	returned := make(chan struct{})
	go func() { cm.Connect(c); close(returned) }()
	require.Eventually(t, func() bool { return c.ID() != 0 }, time.Second, time.Millisecond)
	cm.RemoveRequest(c)
	waitForConnEvent(t, returned)
	require.Equal(t, ConnCanceled, c.State())
}

func TestStartupRemovalByID(t *testing.T) {
	for _, op := range []string{"remove", "disconnect", "stop"} {
		t.Run(op, func(t *testing.T) {
			var dials atomic.Int32
			cm, err := New(&Config{Dial: func(addr net.Addr) (net.Conn, error) {
				dials.Add(1)
				return mockDialer(addr)
			}})
			require.NoError(t, err)
			t.Cleanup(func() { cm.Stop(); cm.Wait() })
			req := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18555"}, Permanent: true}
			done := make(chan struct{})
			go func() { cm.Connect(req); close(done) }()
			require.Eventually(t, func() bool { return req.ID() != 0 }, time.Second, time.Millisecond)
			canceled := make(chan struct{})
			go func() {
				defer close(canceled)
				switch op {
				case "remove":
					cm.Remove(req.ID())
				case "disconnect":
					cm.Disconnect(req.ID())
				case "stop":
					cm.Stop()
				}
			}()
			waitForConnEvent(t, canceled)
			waitForConnEvent(t, done)
			cm.Start()
			require.Equal(t, ConnCanceled, req.State())
			require.Zero(t, dials.Load())
		})
	}
}

// Hold a running registration between handoff and acceptance. A caller
// must never see an ID while a Remove(id) could still reach an empty
// slot ahead of the registration.
func TestPendingIDPublication(t *testing.T) {
	var dials atomic.Int32
	cm, err := New(&Config{Dial: func(addr net.Addr) (net.Conn, error) {
		dials.Add(1)
		return mockDialer(addr)
	}})
	require.NoError(t, err)
	defer cm.Stop()
	// Act as the handler for the first message so the test controls
	// precisely when registration completes.
	cm.started = true
	c := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18555"}}
	returned := make(chan struct{})
	go func() { cm.Connect(c); close(returned) }()
	reg := waitForConnEvent(t, cm.requests).(registerPending)
	require.Same(t, c, reg.c)
	cm.RemoveRequest(c)
	require.False(t, cm.acceptRequest(c))
	close(reg.done)
	waitForConnEvent(t, returned)
	require.Zero(t, c.ID())
	require.Equal(t, ConnCanceled, c.State())
	require.Zero(t, dials.Load())
}

func TestAsynchronousStartSlots(t *testing.T) {
	for _, op := range []string{"live", "removed", "stopped", "running"} {
		t.Run(op, func(t *testing.T) {
			manual := mockAddr{"tcp", "127.0.0.1:18555"}
			auto := mockAddr{"tcp", "127.0.0.1:18556"}
			connected := make(chan *ConnReq, 4)
			var attempts atomic.Int32
			options := Config{
				TargetOutbound: 1,
				Dial:           func(addr net.Addr) (net.Conn, error) { attempts.Add(1); return mockDialer(addr) },
				OnConnection:   func(c *ConnReq, _ net.Conn) { connected <- c },
			}
			if op != "running" {
				options.GetNewAddress = func() (net.Addr, error) { return auto, nil }
			}
			cm, err := New(&options)
			require.NoError(t, err)
			t.Cleanup(func() { cm.Stop(); cm.Wait() })
			c := &ConnReq{Addr: manual, Permanent: true}
			if op == "stopped" {
				cm.Stop()
				cm.ConnectAsync(c)
				require.Zero(t, c.ID())
				require.Zero(t, attempts.Load())
				return
			}
			if op == "running" {
				cm.Start()
			}
			cm.ConnectAsync(c)
			cm.ConnectAsync(c)
			if op != "running" {
				require.NotZero(t, c.ID())
				require.Zero(t, attempts.Load())
			}
			if op == "removed" {
				cm.RemoveRequest(c)
			}
			cm.Start()
			got := waitForConnEvent(t, connected)
			if op == "removed" {
				require.Equal(t, auto, got.Addr)
				require.Equal(t, ConnCanceled, c.State())
			} else {
				require.Same(t, c, got)
				require.Equal(t, manual, got.Addr)
			}
			cm.Stop()
			cm.Wait()
			require.Equal(t, ConnDisconnected, got.State())
			require.Equal(t, int32(1), attempts.Load())
			require.Empty(t, connected)
		})
	}
}
