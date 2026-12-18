// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Resolving an RPC argument must not pause the peer handler. Other
// commands can still list, add or remove a target while DNS is slow.
func TestOutboundLookupIsolation(t *testing.T) {
	for _, mode := range []string{"success", "failure", "duplicate"} {
		t.Run(mode, func(t *testing.T) {
			s := offlineTargetRPC(t)
			cm := s.cfg.ConnMgr
			const (
				host  = "slow.invalid:18602"
				ip    = "127.0.0.2:18602"
				prior = "127.0.0.1:18602"
			)
			require.NoError(t, cm.Connect(prior, true))
			entered := make(chan struct{})
			resolve := make(chan struct{})
			cfg.lookup = func(string) ([]net.IP, error) {
				close(entered)
				<-resolve
				if mode == "failure" {
					return nil, errors.New("no DNS response")
				}
				return []net.IP{net.ParseIP("127.0.0.2")}, nil
			}
			result := make(chan error, 1)
			go func() { result <- cm.Connect(host, true) }()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				close(resolve)
				t.Fatal("did not start lookup")
			}
			other := make(chan error, 1)
			go func() {
				if err := cm.RemoveByAddr(prior); err != nil {
					other <- err
					return
				}
				if len(cm.PersistentPeers()) != 0 {
					other <- errors.New("target registered before resolution")
					return
				}
				if mode == "duplicate" {
					other <- cm.Connect(ip, true)
					return
				}
				other <- nil
			}()
			select {
			case err := <-other:
				close(resolve)
				require.NoError(t, err)
			case <-time.After(2 * time.Second):
				close(resolve)
				<-result
				<-other
				t.Fatal("DNS lookup blocked unrelated peer queries")
			}
			err := <-result
			if mode == "success" {
				require.NoError(t, err)
				require.NoError(t, cm.RemoveByAddr(host))
			} else {
				require.Error(t, err)
				if mode == "duplicate" {
					require.NoError(t, cm.RemoveByAddr(ip))
				}
			}
			require.Empty(t, cm.PersistentPeers())
		})
	}
}

// A query sent to a handler that has exited must terminate on its own.
// Each case uses a private, unbuffered queue just like a running server.
func TestStoppedPeerQueries(t *testing.T) {
	for _, op := range []string{"count", "group", "peers", "targets", "connect", "remove-id", "remove-address", "disconnect-id", "disconnect-address"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			s := &server{query: make(chan interface{}), quit: make(chan struct{})}
			cm := &rpcConnManager{server: s}
			const addr = "127.0.0.1:18602"
			started := make(chan struct{})
			done := make(chan interface{}, 1)
			go func() {
				close(started)
				switch op {
				case "count":
					done <- cm.ConnectedCount()
				case "group":
					done <- s.OutboundGroupCount("local")
				case "peers":
					done <- cm.ConnectedPeers()
				case "targets":
					done <- cm.PersistentPeers()
				case "connect":
					done <- cm.Connect(addr, true)
				case "remove-id":
					done <- cm.RemoveByID(1)
				case "remove-address":
					done <- cm.RemoveByAddr(addr)
				case "disconnect-id":
					done <- cm.DisconnectByID(1)
				case "disconnect-address":
					done <- cm.DisconnectByAddr(addr)
				}
			}()
			<-started
			close(s.quit)
			select {
			case result := <-done:
				switch op {
				case "count", "group", "peers", "targets":
					require.Empty(t, result)
				default:
					err, ok := result.(error)
					require.True(t, ok)
					require.Error(t, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("query still waiting for a stopped peer handler")
			}
		})
	}
}

// Once the handler has accepted a query, it must finish the exchange.
// In particular, its reply must never be stranded on an unbuffered send.
func TestAcceptedPeerQueryAtShutdown(t *testing.T) {
	s := &server{query: make(chan interface{}), quit: make(chan struct{})}
	done := make(chan int32, 1)
	go func() { done <- s.ConnectedCount() }()
	var msg getConnCountMsg
	select {
	case q := <-s.query:
		msg = q.(getConnCountMsg)
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not receive query")
	}
	close(s.quit)
	select {
	case msg.reply <- 7:
	case <-time.After(2 * time.Second):
		t.Fatal("caller abandoned an accepted query")
	}
	require.Equal(t, int32(7), <-done)
}
