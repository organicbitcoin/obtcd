// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package connmgr

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type scriptedListener struct {
	net.Listener
	accept func() (net.Conn, error)
}

func (l scriptedListener) Accept() (net.Conn, error) { return l.accept() }

func TestClosedListenerStopsAccepting(t *testing.T) {
	listener := newFinishingListener()
	var calls atomic.Int32
	reentered := make(chan struct{})
	script := scriptedListener{listener, func() (net.Conn, error) {
		if calls.Add(1) == 1 {
			return nil, fmt.Errorf("accept: %w", net.ErrClosed)
		}
		close(reentered)
		<-listener.stopped
		return nil, net.ErrClosed
	}}
	cm, err := New(&Config{Dial: mockDialer, OnAccept: func(net.Conn) {},
		Listeners: []net.Listener{script}})
	require.NoError(t, err)
	t.Cleanup(func() { cm.Stop(); cm.Wait() })

	// Only start the listener so its return can be observed independently
	// of the connection handler. A second accept would block until Stop.
	done := make(chan struct{})
	cm.wg.Add(1)
	go func() { cm.listenHandler(script); close(done) }()
	select {
	case <-done:
	case <-reentered:
		t.Fatal("Accept called on a closed listener")
	case <-time.After(2 * time.Second):
		t.Fatal("closed listener did not exit")
	}
	require.Equal(t, int32(1), calls.Load())
}

func TestIncompleteAcceptResult(t *testing.T) {
	l := newFinishingListener()
	partial, live := new(trackedConn), new(trackedConn)
	var calls atomic.Int32
	script := scriptedListener{l, func() (net.Conn, error) {
		switch calls.Add(1) {
		case 1:
			return partial, errors.New("accept setup failed")
		case 2:
			return nil, nil
		case 3:
			return live, nil
		default:
			<-l.stopped
			return nil, net.ErrClosed
		}
	}}
	delivered := make(chan net.Conn, 3)
	cm, err := New(&Config{
		Dial: mockDialer, Listeners: []net.Listener{script},
		OnAccept: func(c net.Conn) { delivered <- c },
	})
	require.NoError(t, err)
	cm.Start()
	stop := sync.OnceFunc(func() { cm.Stop(); cm.Wait() })
	t.Cleanup(stop)
	require.Same(t, live, waitForConnEvent(t, delivered))
	stop()
	require.Equal(t, int32(1), partial.closes.Load())
	require.Zero(t, live.closes.Load(), "accepted socket belongs to the callback")
	require.Empty(t, delivered)
}

func TestAcceptBackoff(t *testing.T) {
	l := newFinishingListener()
	var calls atomic.Int32
	recovered := make(chan struct{})
	script := scriptedListener{l, func() (net.Conn, error) {
		switch calls.Add(1) {
		case 1, 2, 3:
			return nil, errors.New("listener temporarily unavailable")
		case 4:
			close(recovered)
		}
		<-l.stopped
		return nil, net.ErrClosed
	}}
	cm, err := New(&Config{
		Dial: mockDialer, Listeners: []net.Listener{script},
		OnAccept: func(net.Conn) {},
	})
	require.NoError(t, err)
	t.Cleanup(func() { cm.Stop(); cm.Wait() })
	start := time.Now()
	cm.Start()
	waitForConnEvent(t, recovered)
	// The first three errors introduce waits of 5, 10 and 20 ms.
	require.GreaterOrEqual(t, time.Since(start), 35*time.Millisecond)
	require.Equal(t, int32(4), calls.Load())
}
