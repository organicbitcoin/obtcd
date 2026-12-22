// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/connmgr"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// handoffConn records closure independently of the remote endpoint and
// supplies a TCP address for a connection that never leaves net.Pipe.
type handoffConn struct {
	net.Conn
	closed      chan struct{}
	once        sync.Once
	remoteCalls atomic.Int32
}

func (c *handoffConn) RemoteAddr() net.Addr {
	c.remoteCalls.Add(1)
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18555}
}

func (c *handoffConn) Close() error {
	defer c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func newHandoffConn(t *testing.T) *handoffConn {
	t.Helper()
	local, remote := net.Pipe()
	t.Cleanup(func() { _ = remote.Close(); _ = local.Close() })
	return &handoffConn{Conn: local, closed: make(chan struct{})}
}

func newHandoffServer(t *testing.T) *server {
	t.Helper()
	return startHandoffServer(t, startupDB(t))
}

func startHandoffServer(t *testing.T, db database.DB) *server {
	t.Helper()
	cfg.DisableListen, cfg.DisableRPC = true, true
	s, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
	require.NoError(t, err)
	s.Start()
	t.Cleanup(func() { require.NoError(t, s.Stop()); s.WaitForShutdown() })
	require.Zero(t, s.ConnectedCount())
	return s
}

func TestPendingPeerShutdown(t *testing.T) {
	for _, inbound := range []bool{true, false} {
		for _, late := range []bool{true, false} {
			name := "outbound"
			if inbound {
				name = "inbound"
			}
			if late {
				name += "/late"
			} else {
				name += "/negotiating"
			}
			t.Run(name, func(t *testing.T) {
				s := newHandoffServer(t)
				c := newHandoffConn(t)
				if late {
					require.NoError(t, s.Stop())
				}
				if inbound {
					s.inboundPeerConnected(c)
				} else {
					req := &connmgr.ConnReq{Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18555}}
					s.outboundPeerConnected(req, c)
				}
				if !late {
					// No version message can arrive, so the peer is still
					// outside the active maps when shutdown starts.
					require.Zero(t, s.ConnectedCount())
					require.Positive(t, c.remoteCalls.Load())
					select {
					case <-c.closed:
						t.Fatal("premature close")
					default:
					}
					require.NoError(t, s.Stop())
				}
				s.WaitForShutdown()
				select {
				case <-c.closed:
				default:
					t.Fatal("server left a pending socket open")
				}
				if late {
					require.Zero(t, c.remoteCalls.Load())
				}
			})
		}
	}
}

func TestConcurrentPeerHandoff(t *testing.T) {
	s := newHandoffServer(t)
	start := make(chan struct{})
	var wg sync.WaitGroup
	const count = 16
	var sockets [count]*handoffConn
	for i := range sockets {
		c := newHandoffConn(t)
		sockets[i] = c
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				s.inboundPeerConnected(c)
			} else {
				dst := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18555 + i}
				s.outboundPeerConnected(&connmgr.ConnReq{Addr: dst}, c)
			}
		}()
	}
	stopped := make(chan error, 1)
	go func() { <-start; stopped <- s.Stop() }()
	close(start)
	wg.Wait()
	require.NoError(t, <-stopped)
	s.WaitForShutdown()
	for i, c := range sockets {
		select {
		case <-c.closed:
		default:
			t.Errorf("peer %d survived shutdown and callback completion", i)
		}
	}
}
