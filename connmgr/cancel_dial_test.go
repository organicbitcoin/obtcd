// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package connmgr

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// Keep the handler running until it has processed the old dial result.
// The next successful registration is a barrier, independent of timing.
func TestCancelWhileDialReturningFailure(t *testing.T) {
	blocked := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	firstReturned := make(chan struct{})
	established := make(chan *ConnReq, 2)
	var attempts atomic.Int32
	cm, err := New(&Config{
		Dial: func(net.Addr) (net.Conn, error) {
			if attempts.Add(1) == 1 {
				close(blocked)
				<-resume
				return nil, errors.New("delayed dial failure")
			}
			return new(trackedConn), nil
		},
		OnConnection: func(c *ConnReq, _ net.Conn) { established <- c },
	})
	require.NoError(t, err)
	cm.Start()
	t.Cleanup(func() {
		release()
		cm.Stop()
		cm.Wait()
	})
	first := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18551"}, Permanent: true}
	go func() {
		defer close(firstReturned)
		cm.Connect(first)
	}()
	waitForConnEvent(t, blocked)
	cm.Remove(first.ID())
	// Remove sends on the handler's unbuffered queue. The failure
	// cannot overtake the cancellation, even if the state update is pending.
	release()
	waitForConnEvent(t, firstReturned)

	second := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18552"}}
	cm.Connect(second)
	require.Same(t, second, waitForConnEvent(t, established))
	require.Equal(t, ConnCanceled, first.State())
	require.Equal(t, ConnEstablished, second.State())
	require.Equal(t, int32(2), attempts.Load())
}
