// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package connmgr

import (
	"net"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// An accepted socket can be ready just as a listener closes. Make
// delivery to the handler deterministic by waiting for Close.
type finishingListener struct {
	started  chan struct{}
	stopped  chan struct{}
	accepted *trackedConn
	closes   atomic.Int32
}

func newFinishingListener() *finishingListener {
	return &finishingListener{
		started: make(chan struct{}), stopped: make(chan struct{}),
		accepted: new(trackedConn),
	}
}

func (*finishingListener) Addr() net.Addr { return mockAddr{"tcp", "127.0.0.1:18595"} }

func (l *finishingListener) Accept() (net.Conn, error) {
	close(l.started)
	<-l.stopped
	return l.accepted, nil
}

func (l *finishingListener) Close() error {
	if l.closes.Add(1) == 1 {
		close(l.stopped)
	}
	return nil
}

func TestAcceptDuringShutdown(t *testing.T) {
	listener := newFinishingListener()
	delivered := make(chan net.Conn, 1)
	cm, err := New(&Config{
		Listeners: []net.Listener{listener},
		OnAccept:  func(c net.Conn) { delivered <- c },
		Dial:      mockDialer,
	})
	require.NoError(t, err)
	cm.Start()
	waitForConnEvent(t, listener.started)
	cm.Stop()
	cm.Wait()
	require.Equal(t, int32(1), listener.closes.Load())
	require.Equal(t, int32(1), listener.accepted.closes.Load())
	require.Empty(t, delivered)
}

func TestListenerOwnership(t *testing.T) {
	for _, event := range []string{"enabled", "disabled", "config-reused"} {
		t.Run(event, func(t *testing.T) {
			first, other := newFinishingListener(), newFinishingListener()
			cfg := Config{Listeners: []net.Listener{first}, Dial: mockDialer}
			if event != "disabled" {
				cfg.OnAccept = func(c net.Conn) { _ = c.Close() }
			}
			cm, err := New(&cfg)
			require.NoError(t, err)
			if event == "config-reused" {
				cfg.Listeners[0] = other
			}
			cm.Stop()
			cm.Stop()
			cm.Wait()
			want := int32(1)
			if event == "disabled" {
				want = 0
			}
			require.Equal(t, want, first.closes.Load())
			require.Zero(t, other.closes.Load())
		})
	}
}
