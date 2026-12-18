// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package connmgr

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Repeating Connect for a single request must not race the original
// dial, replace its socket, or reopen a removed connection.
func TestRepeatedConnect(t *testing.T) {
	for _, event := range []string{"dialing", "established", "removed", "canceled"} {
		t.Run(event, func(t *testing.T) {
			first := new(trackedConn)
			var dials atomic.Int32
			started, finish := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(finish) })
			defer release()
			connected := make(chan net.Conn, 2)
			disconnected := make(chan ConnState, 1)
			cm, err := New(&Config{
				Dial: func(net.Addr) (net.Conn, error) {
					if dials.Add(1) == 1 {
						close(started)
						<-finish
						return first, nil
					}
					return new(trackedConn), nil
				},
				OnConnection:    func(_ *ConnReq, c net.Conn) { connected <- c },
				OnDisconnection: func(c *ConnReq) { disconnected <- c.State() },
			})
			require.NoError(t, err)
			cm.Start()
			t.Cleanup(func() { cm.Stop(); cm.Wait() })
			req := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18596"}}
			done := make(chan struct{})
			go func() { cm.Connect(req); close(done) }()
			waitForConnEvent(t, started)
			id := req.ID()
			switch event {
			case "canceled":
				cm.Remove(id)
				require.Eventually(t, func() bool { return req.State() == ConnCanceled }, time.Second, time.Millisecond)
			case "dialing":
				// Leave the initial dial outstanding.
			case "established", "removed":
				release()
				require.Same(t, first, waitForConnEvent(t, connected))
				if event == "removed" {
					cm.Remove(id)
					require.Equal(t, ConnDisconnected, waitForConnEvent(t, disconnected))
				}
			}

			cm.Connect(req)
			release()
			waitForConnEvent(t, done)
			require.Equal(t, int32(1), dials.Load())
			require.Equal(t, id, req.ID())
			if event == "dialing" {
				require.Same(t, first, waitForConnEvent(t, connected))
			}
			require.Empty(t, connected)
		})
	}
}

func TestManualRetryAfterFailure(t *testing.T) {
	var dials atomic.Int32
	connected := make(chan *ConnReq, 2)
	cm, err := New(&Config{
		Dial: func(net.Addr) (net.Conn, error) {
			if dials.Add(1) == 1 {
				return nil, errors.New("first attempt failed")
			}
			return new(trackedConn), nil
		},
		OnConnection: func(c *ConnReq, _ net.Conn) { connected <- c },
	})
	require.NoError(t, err)
	cm.Start()
	t.Cleanup(func() { cm.Stop(); cm.Wait() })
	req := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18597"}}
	cm.Connect(req)
	id := req.ID()
	require.Eventually(t, func() bool { return req.State() == ConnFailing }, time.Second, time.Millisecond)
	cm.Connect(req)
	require.Same(t, req, waitForConnEvent(t, connected))
	require.Equal(t, id, req.ID())
	require.Equal(t, ConnEstablished, req.State())
	require.Equal(t, int32(2), dials.Load())
}

// Exactly one caller owns registration and the resulting dial, including
// when all calls begin before the request has an ID.
func TestConcurrentFirstConnect(t *testing.T) {
	const n = 16
	var dials atomic.Int32
	start, finish := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	defer release()
	dialing := make(chan struct{}, n)
	connected := make(chan *ConnReq, n)
	cm, err := New(&Config{
		Dial: func(net.Addr) (net.Conn, error) {
			dials.Add(1)
			dialing <- struct{}{}
			<-finish
			return new(trackedConn), nil
		},
		OnConnection: func(c *ConnReq, _ net.Conn) { connected <- c },
	})
	require.NoError(t, err)
	cm.Start()
	t.Cleanup(func() { cm.Stop(); cm.Wait() })
	req := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18598"}}
	returned := make(chan struct{}, n)
	for range n {
		go func() { <-start; cm.Connect(req); returned <- struct{}{} }()
	}
	close(start)
	waitForConnEvent(t, dialing)
	for range n - 1 {
		waitForConnEvent(t, returned)
	}
	release()
	waitForConnEvent(t, returned)
	require.Same(t, req, waitForConnEvent(t, connected))
	require.Equal(t, uint64(1), req.ID())
	require.Equal(t, int32(1), dials.Load())
	require.Equal(t, ConnEstablished, req.State())
}
