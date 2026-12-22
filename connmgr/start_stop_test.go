// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package connmgr

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type observedListener struct {
	*finishingListener
	used atomic.Int32
}

func (l *observedListener) Addr() net.Addr {
	l.used.Add(1)
	return l.finishingListener.Addr()
}

func TestStartAfterStopLeavesListenersAlone(t *testing.T) {
	l := &observedListener{finishingListener: newFinishingListener()}
	cm, err := New(&Config{
		Dial: mockDialer, Listeners: []net.Listener{l},
		OnAccept: func(net.Conn) {},
	})
	require.NoError(t, err)
	cm.Stop()
	cm.Wait()
	cm.Start()
	cm.Wait()
	require.Equal(t, int32(1), l.closes.Load())
	require.Zero(t, l.used.Load(), "started a handler after releasing the listener")
}

func TestStartStopAndWait(t *testing.T) {
	l := newFinishingListener()
	cm, err := New(&Config{
		Dial: mockDialer, Listeners: []net.Listener{l},
		OnAccept: func(c net.Conn) { _ = c.Close() },
	})
	require.NoError(t, err)

	var callers sync.WaitGroup
	begin := make(chan struct{})
	for i := range 12 {
		callers.Add(1)
		go func() {
			defer callers.Done()
			<-begin
			if i%2 == 0 {
				cm.Start()
			} else {
				cm.Stop()
				cm.Wait()
			}
		}()
	}
	close(begin)
	callers.Wait()
	cm.Wait()
	require.Equal(t, int32(1), l.closes.Load())
}

type slowCloseListener struct {
	*finishingListener
	closing chan struct{}
	release chan struct{}
}

func (l *slowCloseListener) Close() error {
	close(l.closing)
	<-l.release
	return l.finishingListener.Close()
}

// A slow listener must not hold up unrelated requests that
// were waiting for the connection handler to start.
func TestPendingConnectDuringSlowListenerClose(t *testing.T) {
	l := &slowCloseListener{newFinishingListener(), make(chan struct{}), make(chan struct{})}
	cm, err := New(&Config{
		Dial: mockDialer, Listeners: []net.Listener{l},
		OnAccept: func(net.Conn) {},
	})
	require.NoError(t, err)
	req := &ConnReq{Addr: mockAddr{"tcp", "127.0.0.1:18558"}}
	returned, stopped := make(chan struct{}), make(chan struct{})
	go func() { cm.Connect(req); close(returned) }()
	release := sync.OnceFunc(func() { close(l.release) })
	t.Cleanup(func() {
		release()
		cm.Stop()
		cm.Wait()
	})
	require.Eventually(t, func() bool { return req.ID() != 0 }, time.Second, time.Millisecond)
	go func() { cm.Stop(); close(stopped) }()
	waitForConnEvent(t, l.closing)
	waitForConnEvent(t, returned)
	require.Equal(t, ConnCanceled, req.State())
	select {
	case <-stopped:
		t.Fatal("Stop must retain ownership until Close returns")
	default:
	}
	release()
	waitForConnEvent(t, stopped)
	require.Equal(t, int32(1), l.closes.Load())
}
