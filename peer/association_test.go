// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package peer

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

type associationConn struct {
	net.Conn
	remote  net.Addr
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	closes  atomic.Int32
}

func (c *associationConn) RemoteAddr() net.Addr {
	if c.entered != nil {
		c.once.Do(func() { close(c.entered) })
		<-c.release
	}
	return c.remote
}

func (c *associationConn) Close() error {
	c.closes.Add(1)
	return c.Conn.Close()
}

func newAssociationConn(t *testing.T) *associationConn {
	t.Helper()
	local, remote := net.Pipe()
	t.Cleanup(func() { _ = local.Close(); _ = remote.Close() })
	return &associationConn{
		Conn: local, remote: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18555},
	}
}

// A peer can be withdrawn before an asynchronous socket handoff.
func TestAssociateAfterDisconnect(t *testing.T) {
	p := NewInboundPeer(&Config{})
	c := newAssociationConn(t)
	p.Disconnect()
	p.AssociateConnection(c)
	require.Equal(t, int32(1), c.closes.Load())
	require.False(t, p.Connected())
	require.Nil(t, p.LocalAddr())
	require.Nil(t, p.NA())
	require.Empty(t, p.Addr())
	require.True(t, p.TimeConnected().IsZero())
}

func TestAssociateDuringDisconnect(t *testing.T) {
	p := NewInboundPeer(&Config{})
	c := newAssociationConn(t)
	c.entered, c.release = make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(c.release) })
	defer release()
	t.Cleanup(p.Disconnect)
	returned := make(chan struct{})
	go func() { p.AssociateConnection(c); close(returned) }()
	waitForPeerSignal(t, c.entered, "address lookup")
	require.False(t, p.Connected(), "published peer before address initialization")
	require.Nil(t, p.LocalAddr())
	require.True(t, p.StatsSnapshot().ConnTime.IsZero())
	require.Nil(t, p.NA())
	require.Empty(t, p.Addr())

	stopped := make(chan struct{})
	go func() { p.Disconnect(); close(stopped) }()
	waitForPeerSignal(t, stopped, "disconnect during address lookup")
	release()
	waitForPeerSignal(t, returned, "association")
	waitForPeerSignal(t, p.queueQuit, "startup cleanup")
	require.Equal(t, int32(1), c.closes.Load())
	require.False(t, p.Connected())
	require.True(t, p.TimeConnected().IsZero())
	require.Empty(t, p.Addr())
	require.Nil(t, p.NA())
}

func TestAssociatePublishesPeer(t *testing.T) {
	p := NewInboundPeer(&Config{})
	c := newAssociationConn(t)
	t.Cleanup(p.Disconnect)
	p.AssociateConnection(c)
	require.True(t, p.Connected())
	require.Equal(t, c.LocalAddr(), p.LocalAddr())
	require.Equal(t, c.remote.String(), p.Addr())
	require.Equal(t, p.Addr(), p.StatsSnapshot().Addr)
	require.False(t, p.TimeConnected().IsZero())
	require.Equal(t, p.TimeConnected(), p.StatsSnapshot().ConnTime)
	require.Equal(t, uint16(18555), p.NA().Port)
	p.AssociateConnection(c)
	require.Zero(t, c.closes.Load())
	p.Disconnect()
	p.Disconnect()
	waitForPeerSignal(t, p.queueQuit, "negotiation cleanup")
	require.Equal(t, int32(1), c.closes.Load())
}

func TestConcurrentPeerAssociation(t *testing.T) {
	p := NewInboundPeer(&Config{})
	c := newAssociationConn(t)
	p.AssociateConnection(nil)
	require.False(t, p.Connected())
	begin := make(chan struct{})
	var callers sync.WaitGroup
	for i := range 12 {
		callers.Add(1)
		go func() {
			defer callers.Done()
			<-begin
			if i%2 == 0 {
				p.AssociateConnection(c)
				return
			}
			for range 20 {
				snap := p.StatsSnapshot()
				if snap.ConnTime.IsZero() != (snap.Addr == "") {
					t.Errorf("partial connection snapshot: time=%v addr=%q", snap.ConnTime, snap.Addr)
				}
				_ = p.LocalAddr()
				_ = p.NA()
				_ = p.String()
				_ = p.TimeConnected()
			}
		}()
	}
	close(begin)
	callers.Wait()
	require.True(t, p.Connected())
	p.Disconnect()
	waitForPeerSignal(t, p.queueQuit, "concurrent association cleanup")
	require.Equal(t, int32(1), c.closes.Load())
}

func TestDisconnectNotify(t *testing.T) {
	p := NewInboundPeer(&Config{})
	c := newAssociationConn(t)
	notify := p.DisconnectNotify()
	require.NotNil(t, notify)
	p.AssociateConnection(c)
	require.True(t, p.Connected())
	select {
	case <-notify:
		t.Fatal("closed while still connected")
	default:
	}
	p.Disconnect()
	require.Equal(t, int32(1), c.closes.Load())
	require.False(t, p.Connected())
	for _, ch := range []<-chan struct{}{notify, p.DisconnectNotify()} {
		select {
		case _, ok := <-ch:
			require.False(t, ok)
		default:
			t.Fatal("disconnect notification not broadcast")
		}
	}
	p.Disconnect()
	p.WaitForDisconnect()
}
