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

func TestAutomaticAddressFailure(t *testing.T) {
	addr := mockAddr{"tcp", "127.0.0.1:18556"}
	for _, tc := range []struct {
		name string
		addr net.Addr
		err  error
	}{
		{"missing address", nil, nil},
		{"error", nil, errors.New("no available address")},
		{"address with error", addr, errors.New("incomplete lookup")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lookups, dials atomic.Int32
			connected := make(chan *ConnReq, 1)
			cm, err := New(&Config{
				TargetOutbound: 1,
				GetNewAddress: func() (net.Addr, error) {
					if lookups.Add(1) == 1 {
						return tc.addr, tc.err
					}
					return addr, nil
				},
				Dial: func(net.Addr) (net.Conn, error) {
					dials.Add(1)
					return new(trackedConn), nil
				},
				OnConnection: func(c *ConnReq, _ net.Conn) { connected <- c },
			})
			require.NoError(t, err)
			cm.Start()
			t.Cleanup(func() { cm.Stop(); cm.Wait() })
			c := waitForConnEvent(t, connected)
			require.Equal(t, addr, c.Addr)
			require.Equal(t, uint64(2), c.ID())
			require.Equal(t, ConnEstablished, c.State())
			require.Equal(t, int32(2), lookups.Load())
			require.Equal(t, int32(1), dials.Load())
		})
	}
}

// Hold the registration acknowledgement or lookup response while
// cancellation wins. Inspect the same request the handler would own.
func TestCanceledAddressLookup(t *testing.T) {
	for _, event := range []string{"before lookup", "during lookup"} {
		t.Run(event, func(t *testing.T) {
			started, finish := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(finish) })
			defer release()
			var dials, lookups atomic.Int32
			cm, err := New(&Config{
				GetNewAddress: func() (net.Addr, error) {
					lookups.Add(1)
					close(started)
					<-finish
					return mockAddr{"tcp", "127.0.0.1:18557"}, nil
				},
				Dial: func(net.Addr) (net.Conn, error) {
					dials.Add(1)
					return new(trackedConn), nil
				},
			})
			require.NoError(t, err)
			defer cm.Stop()
			// Simulate the running handler path. Before Start requests
			// are staged directly instead of sent over cm.requests.
			cm.started = true
			done := make(chan struct{})
			go func() { cm.NewConnReq(); close(done) }()
			m := waitForConnEvent(t, cm.requests).(registerPending)
			require.True(t, cm.acceptRequest(m.c))
			require.NotZero(t, m.c.ID())
			var want int32
			if event == "before lookup" {
				m.c.updateState(ConnCanceled)
				close(m.done)
			} else {
				close(m.done)
				waitForConnEvent(t, started)
				m.c.updateState(ConnCanceled)
				want = 1
			}
			release()
			waitForConnEvent(t, done)
			require.Equal(t, want, lookups.Load())
			require.Zero(t, dials.Load())
			require.Equal(t, ConnCanceled, m.c.State())
			require.Nil(t, m.c.Addr, "late address published on a canceled request")
		})
	}
}

func TestMissingManualAddress(t *testing.T) {
	var dials atomic.Int32
	cm, err := New(&Config{Dial: func(net.Addr) (net.Conn, error) {
		dials.Add(1)
		return new(trackedConn), nil
	}})
	require.NoError(t, err)
	cm.Start()
	t.Cleanup(func() { cm.Stop(); cm.Wait() })
	c := &ConnReq{}
	cm.Connect(c)
	require.Eventually(t, func() bool {
		return c.State() != ConnPending
	}, time.Second, time.Millisecond)
	require.Equal(t, ConnFailing, c.State())
	require.Zero(t, dials.Load())
}
