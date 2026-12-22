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

// IDs are unique only within a manager. Stale callers holding the old
// request must not act on an unrelated request in a new manager.
func TestRequestOwner(t *testing.T) {
	for _, action := range []string{"remove", "retry"} {
		t.Run(action, func(t *testing.T) {
			var attempts, otherAttempts atomic.Int32
			connections := make(chan *ConnReq, 4)
			manager := func(dial func(net.Addr) (net.Conn, error)) *ConnManager {
				t.Helper()
				cm, err := New(&Config{Dial: dial,
					OnConnection: func(c *ConnReq, _ net.Conn) { connections <- c },
				})
				require.NoError(t, err)
				cm.Start()
				t.Cleanup(func() { cm.Stop(); cm.Wait() })
				return cm
			}
			first := manager(func(net.Addr) (net.Conn, error) {
				if attempts.Add(1) == 1 {
					return nil, errors.New("first dial failed")
				}
				return new(trackedConn), nil
			})
			other := manager(func(net.Addr) (net.Conn, error) {
				otherAttempts.Add(1)
				return new(trackedConn), nil
			})
			failed := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18561"}}
			live := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18562"}}
			first.Connect(failed)
			require.Eventually(t, func() bool {
				return failed.State() == ConnFailing
			}, time.Second, time.Millisecond)
			other.Connect(live)
			require.Same(t, live, waitForConnEvent(t, connections))
			require.Equal(t, failed.ID(), live.ID())

			if action == "remove" {
				other.RemoveRequest(failed)
			} else {
				other.Connect(failed)
			}
			// Registration is a barrier for the previous command.
			next := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18563"}}
			other.Connect(next)
			require.Same(t, next, waitForConnEvent(t, connections))
			require.Equal(t, ConnEstablished, live.State())
			require.Equal(t, int32(2), otherAttempts.Load())
			require.Equal(t, ConnFailing, failed.State())
			first.Connect(failed)
			require.Same(t, failed, waitForConnEvent(t, connections))
			require.Equal(t, int32(2), attempts.Load())
		})
	}
}

func TestRequestOwnerBeforeRegistration(t *testing.T) {
	a, err := New(&Config{Dial: mockDialer})
	require.NoError(t, err)
	b, err := New(&Config{Dial: mockDialer})
	require.NoError(t, err)
	defer b.Stop()
	t.Cleanup(func() { a.Stop(); a.Wait() })
	c := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18564"}}
	done := make(chan struct{})
	go func() { a.Connect(c); close(done) }()
	require.Eventually(t, func() bool { return c.ID() != 0 }, time.Second, time.Millisecond)
	b.RemoveRequest(c)
	require.Equal(t, ConnPending, c.State())
	a.RemoveRequest(c)
	a.Start()
	waitForConnEvent(t, done)
	require.Equal(t, ConnCanceled, c.State())
}
