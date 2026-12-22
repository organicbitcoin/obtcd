// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// rpcLifecycleListener exercises http.Server.Serve without opening a port.
type rpcLifecycleListener struct {
	closed    chan struct{}
	entered   chan struct{}
	accepts   atomic.Int32
	closeOnce sync.Once
	acceptErr error
	err       error
}

func (l *rpcLifecycleListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

func (l *rpcLifecycleListener) Accept() (net.Conn, error) {
	if l.accepts.Add(1) == 1 {
		close(l.entered)
	}
	if l.acceptErr != nil {
		return nil, l.acceptErr
	}
	<-l.closed
	return nil, net.ErrClosed
}

func (l *rpcLifecycleListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return l.err
}

func newLifecycleRPC(t *testing.T) (*rpcServer, *rpcLifecycleListener) {
	t.Helper()
	l := &rpcLifecycleListener{
		closed: make(chan struct{}), entered: make(chan struct{}),
		err: errors.New("injected RPC listener close failure"),
	}
	s := &rpcServer{cfg: rpcserverConfig{Listeners: []net.Listener{l}}, quit: make(chan int)}
	s.ntfnMgr = newWsNotificationManager(s)
	t.Cleanup(func() { _ = s.Stop() })
	return s, l
}

func TestRPCRepeatedStopResult(t *testing.T) {
	s, l := newLifecycleRPC(t)
	require.ErrorIs(t, s.Stop(), l.err)
	require.ErrorIs(t, s.Stop(), l.err)
	s.Start()
	s.wg.Wait()
	require.Zero(t, l.accepts.Load(), "closed listener was reused")
}

func TestRPCConcurrentLifecycle(t *testing.T) {
	for _, initial := range []bool{false, true} {
		s, l := newLifecycleRPC(t)
		if initial {
			s.Start()
			select {
			case <-l.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("listener did not start")
			}
		}
		const count = 12
		start := make(chan struct{})
		stopped := make(chan error, count)
		started := make(chan struct{}, count)
		for range count {
			go func() { <-start; s.Start(); started <- struct{}{} }()
			go func() { <-start; stopped <- s.Stop() }()
		}
		close(start)
		timer := time.After(5 * time.Second)
		for range count {
			select {
			case err := <-stopped:
				require.ErrorIs(t, err, l.err)
			case <-timer:
				t.Fatal("RPC shutdown blocked")
			}
			select {
			case <-started:
			case <-timer:
				t.Fatal("RPC start blocked")
			}
		}
		select {
		case <-s.quit:
		default:
			t.Fatal("RPC quit signal missing")
		}
		require.LessOrEqual(t, l.accepts.Load(), int32(1))
	}
}

func TestRPCUnexpectedListenerExit(t *testing.T) {
	s, first := newLifecycleRPC(t)
	first.acceptErr = errors.New("first listener failed during accept")
	second := &rpcLifecycleListener{
		closed: make(chan struct{}), entered: make(chan struct{}),
		acceptErr: errors.New("second listener failed during accept"),
	}
	healthy := &rpcLifecycleListener{closed: make(chan struct{}), entered: make(chan struct{})}
	s.cfg.Listeners = append(s.cfg.Listeners, second, healthy)
	s.Start()
	for _, ch := range []<-chan struct{}{first.closed, second.closed, healthy.entered} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("listener did not reach expected state")
		}
	}
	select {
	case <-healthy.closed:
		t.Fatal("an unrelated listener was stopped")
	default:
	}
	for range 2 {
		err := s.Stop()
		require.ErrorIs(t, err, first.acceptErr)
		require.ErrorIs(t, err, second.acceptErr)
		require.ErrorIs(t, err, first.err)
		require.NotErrorIs(t, err, net.ErrClosed)
	}
}

type rpcPipeListener struct {
	*rpcLifecycleListener
	conn net.Conn
}

func (l *rpcPipeListener) Accept() (net.Conn, error) {
	if l.accepts.Add(1) == 1 {
		return l.conn, nil
	}
	<-l.closed
	return nil, net.ErrClosed
}

type rpcIdleConn struct {
	net.Conn
	reading  chan struct{}
	closed   chan struct{}
	readOnce sync.Once
	stopOnce sync.Once
}

func (c *rpcIdleConn) Read(p []byte) (int, error) {
	c.readOnce.Do(func() { close(c.reading) })
	return c.Conn.Read(p)
}

func (c *rpcIdleConn) Close() error {
	err := c.Conn.Close()
	c.stopOnce.Do(func() { close(c.closed) })
	return err
}

func TestRPCShutdownBeforeRequest(t *testing.T) {
	s, l := newLifecycleRPC(t)
	l.err = nil
	local, remote := net.Pipe()
	t.Cleanup(func() { _ = remote.Close(); _ = local.Close() })
	c := &rpcIdleConn{Conn: local, reading: make(chan struct{}), closed: make(chan struct{})}
	s.cfg.Listeners[0] = &rpcPipeListener{l, c}
	s.Start()
	select {
	case <-c.reading:
	case <-time.After(5 * time.Second):
		t.Fatal("HTTP service did not begin reading")
	}
	require.NoError(t, s.Stop())
	select {
	case <-c.closed:
	default:
		t.Fatal("RPC shutdown left an accepted socket open")
	}
}
