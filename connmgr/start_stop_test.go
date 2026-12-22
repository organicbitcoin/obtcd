// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package connmgr

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"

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
