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

// Dial adapters may report an error after obtaining a socket or fail
// to supply a socket on success. A later manual retry must still work.
func TestIncompleteDialResult(t *testing.T) {
	for _, tc := range []struct {
		name   string
		socket net.Conn
		err    error
	}{
		{"missing socket", nil, nil},
		{"socket with error", new(trackedConn), errors.New("dial setup failed")},
		{"no socket on failure", nil, errors.New("dial failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			live := new(trackedConn)
			delivered := make(chan net.Conn, 2)
			cm, err := New(&Config{
				Dial: func(net.Addr) (net.Conn, error) {
					if calls.Add(1) == 1 {
						return tc.socket, tc.err
					}
					return live, nil
				},
				OnConnection: func(_ *ConnReq, conn net.Conn) { delivered <- conn },
			})
			require.NoError(t, err)
			cm.Start()
			t.Cleanup(func() { cm.Stop(); cm.Wait() })

			req := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18553"}}
			cm.Connect(req)
			require.Eventually(t, func() bool {
				return req.State() != ConnPending
			}, time.Second, time.Millisecond)
			require.Equal(t, ConnFailing, req.State())
			if tc.socket != nil {
				require.Equal(t, int32(1), tc.socket.(*trackedConn).closes.Load())
			}
			cm.Connect(req)
			require.Same(t, live, waitForConnEvent(t, delivered))
			require.Equal(t, ConnEstablished, req.State())
			require.Equal(t, int32(2), calls.Load())
		})
	}
}
