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

// An RPC can withdraw a persistent target immediately after its
// asynchronous Connect call, even before an ID has been assigned.
func TestRemoveRequest(t *testing.T) {
	for _, event := range []string{"before-connect", "before-registration", "during-dial", "established"} {
		t.Run(event, func(t *testing.T) {
			var calls atomic.Int32
			socket := new(trackedConn)
			dialing, release := make(chan struct{}), make(chan struct{})
			connected := make(chan *ConnReq, 1)
			cm, err := New(&Config{
				Dial: func(net.Addr) (net.Conn, error) {
					calls.Add(1)
					close(dialing)
					<-release
					return socket, nil
				},
				OnConnection: func(c *ConnReq, _ net.Conn) { connected <- c },
			})
			require.NoError(t, err)
			t.Cleanup(func() { cm.Stop(); cm.Wait() })
			c := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18601"}, Permanent: true}
			if event == "before-connect" {
				cm.RemoveRequest(c)
				cm.Start()
				cm.Connect(c)
				require.Equal(t, ConnCanceled, c.State())
				require.Zero(t, calls.Load())
				return
			}
			done := make(chan struct{})
			go func() { cm.Connect(c); close(done) }()
			require.Eventually(t, func() bool { return c.ID() != 0 }, time.Second, time.Millisecond)
			if event == "before-registration" {
				cm.RemoveRequest(c)
				cm.Start()
				waitForConnEvent(t, done)
				require.Equal(t, ConnCanceled, c.State())
				require.Zero(t, calls.Load())
				return
			}
			cm.Start()
			waitForConnEvent(t, dialing)
			want := ConnCanceled
			if event == "established" {
				close(release)
				require.Same(t, c, waitForConnEvent(t, connected))
				want = ConnDisconnected
			}
			cm.RemoveRequest(c)
			if event == "during-dial" {
				close(release)
			}
			waitForConnEvent(t, done)
			require.Eventually(t, func() bool {
				return c.State() == want && socket.closes.Load() == 1
			}, time.Second, time.Millisecond)
			require.Empty(t, connected)
			require.Equal(t, int32(1), calls.Load())
		})
	}
}
