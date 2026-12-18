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

type trackedConn struct {
	mockConn
	closes atomic.Int32
}

func (c *trackedConn) Close() error {
	c.closes.Add(1)
	return nil
}

// The outgoing socket has a single owner even if the dial finishes
// after the manager has already shut down.
func TestOutboundShutdown(t *testing.T) {
	for _, event := range []string{"established", "removed", "late-success", "late-failure", "canceled"} {
		t.Run(event, func(t *testing.T) {
			socket := new(trackedConn)
			started := make(chan struct{})
			finish := make(chan struct{})
			release := sync.OnceFunc(func() { close(finish) })
			defer release()
			connected := make(chan *ConnReq, 2)
			disconnected := make(chan ConnState, 2)
			cm, err := New(&Config{
				Dial: func(net.Addr) (net.Conn, error) {
					close(started)
					<-finish
					if event == "late-failure" {
						return nil, errors.New("dial finished after shutdown")
					}
					return socket, nil
				},
				OnConnection:    func(c *ConnReq, _ net.Conn) { connected <- c },
				OnDisconnection: func(c *ConnReq) { disconnected <- c.State() },
			})
			require.NoError(t, err)
			cm.Start()
			stop := sync.OnceFunc(func() { cm.Stop(); cm.Wait() })
			t.Cleanup(stop)
			req := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18593"}, Permanent: true}
			returned := make(chan struct{})
			go func() { cm.Connect(req); close(returned) }()
			waitForConnEvent(t, started)
			require.Equal(t, ConnPending, req.State())
			want := ConnCanceled
			switch event {
			case "established", "removed":
				release()
				require.Same(t, req, waitForConnEvent(t, connected))
				require.Equal(t, ConnEstablished, req.State())
				if event == "removed" {
					cm.Remove(req.ID())
					require.Equal(t, ConnDisconnected, waitForConnEvent(t, disconnected))
				}
				want = ConnDisconnected
			case "canceled":
				cm.Remove(req.ID())
				require.Eventually(t, func() bool { return req.State() == ConnCanceled }, time.Second, time.Millisecond)
			}
			// An uncooperative dial must not block Wait. Once it
			// returns, ownership cannot be passed to a stopped handler.
			stop()
			release()
			waitForConnEvent(t, returned)
			closes := int32(1)
			if event == "late-failure" {
				closes = 0
			}
			require.Equal(t, closes, socket.closes.Load())
			require.Equal(t, want, req.State())
			require.Empty(t, connected)
			require.Empty(t, disconnected)
		})
	}
}

func TestStopBeforeRegistration(t *testing.T) {
	cm, err := New(&Config{Dial: mockDialer})
	require.NoError(t, err)
	req := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18594"}}
	done := make(chan struct{})
	go func() { cm.Connect(req); close(done) }()
	require.Eventually(t, func() bool { return req.ID() != 0 }, time.Second, time.Millisecond)
	cm.Stop()
	cm.Wait()
	waitForConnEvent(t, done)
	require.Equal(t, ConnCanceled, req.State())
}
