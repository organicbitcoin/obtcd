// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/addrmgr"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/connmgr"
	"github.com/btcsuite/btcd/wire"

	"github.com/stretchr/testify/require"
)

func TestOutboundAddressLookup(t *testing.T) {
	saved := cfg
	t.Cleanup(func() { cfg = saved })
	cfg = &config{}
	failure := errors.New("no resolver result")
	for _, tc := range []struct {
		name    string
		target  string
		ips     []net.IP
		err     error
		want    string
		lookups int
	}{
		{"ipv4", "127.0.0.1:1", nil, nil, "127.0.0.1:1", 0},
		{"ipv6", "[::1]:65535", nil, nil, "[::1]:65535", 0},
		{"missing port", "host.invalid", nil, nil, "", 0},
		{"missing host", ":18555", []net.IP{net.IPv4(127, 0, 0, 1)}, nil, "", 0},
		{"zero port", "host.invalid:0", nil, nil, "", 0},
		{"high port", "host.invalid:65536", nil, nil, "", 0},
		{"empty result", "host.invalid:18555", nil, nil, "", 1},
		{"invalid result", "host.invalid:18555", []net.IP{nil, {1, 2}}, nil, "", 1},
		{"first usable", "host.invalid:18555", []net.IP{nil, {127, 0, 0, 1}, net.IPv6loopback}, nil, "127.0.0.1:18555", 1},
		{"partial", "host.invalid:18555", []net.IP{net.IPv6loopback}, failure, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			cfg.lookup = func(string) ([]net.IP, error) {
				calls++
				return tc.ips, tc.err
			}
			got, err := addrStringToNetAddr(tc.target)
			require.Equal(t, tc.lookups, calls)
			if tc.want == "" {
				require.Error(t, err)
				require.Nil(t, got)
				if tc.err != nil {
					require.ErrorIs(t, err, tc.err)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got.String())
		})
	}
}

func TestOutboundAddressOwnsIP(t *testing.T) {
	saved := cfg
	t.Cleanup(func() { cfg = saved })
	ip := net.IP{127, 0, 0, 1}
	cfg = &config{lookup: func(string) ([]net.IP, error) { return []net.IP{ip}, nil }}
	dst, err := addrStringToNetAddr("host.invalid:18555")
	require.NoError(t, err)
	ip[3]++
	require.Equal(t, "127.0.0.1:18555", dst.String())
}

func TestOutboundAddressSelection(t *testing.T) {
	// Exactly one routable record makes the selection deterministic. No
	// resolver or network connection is involved in this test.
	for _, tc := range []struct {
		name                    string
		port                    uint16
		recent, busy            bool
		stopBefore, stopOnReply bool
		queries                 int
		accept                  bool
	}{
		{name: "default port", port: 18555, queries: 1, accept: true},
		{name: "recent", port: 18555, recent: true, queries: 31, accept: true},
		{name: "alternate port", port: 65535, queries: 51, accept: true},
		{name: "occupied", port: 18555, busy: true, queries: 100},
		{name: "unusable port", port: 0},
		{name: "stopping", port: 18555, stopBefore: true},
		{name: "last reply", port: 18555, stopOnReply: true, queries: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &server{
				quit: make(chan struct{}), query: make(chan interface{}),
				addrManager: addrmgr.New(t.TempDir(), nil),
				chainParams: &chaincfg.Params{DefaultPort: "18555"},
			}
			_, err := s.newOutboundAddress()
			require.Error(t, err)
			na := wire.NetAddressV2FromBytes(time.Now(), wire.SFNodeNetwork, net.IPv4(8, 8, 0, 1), tc.port)
			s.addrManager.AddAddress(na, na)
			if tc.recent {
				s.addrManager.Attempt(na)
			}
			ka := s.addrManager.GetAddress()
			require.NotNil(t, ka)
			last := ka.LastAttempt()
			stop := func() {
				atomic.StoreInt32(&s.shutdown, 1)
				close(s.quit)
			}
			if tc.stopBefore {
				stop()
			}

			type result struct {
				addr net.Addr
				err  error
			}
			done := make(chan result, 1)
			go func() {
				addr, err := s.newOutboundAddress()
				done <- result{addr, err}
			}()
			queries := 0
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			for {
				select {
				case raw := <-s.query:
					q := raw.(getOutboundGroup)
					queries++
					require.Equal(t, addrmgr.GroupKey(na), q.key)
					if tc.stopOnReply && queries == 1 {
						stop()
					}
					if tc.busy {
						q.reply <- 1
					} else {
						q.reply <- 0
					}
				case got := <-done:
					require.Equal(t, tc.queries, queries)
					if !tc.accept {
						require.Error(t, got.err)
						require.Nil(t, got.addr)
						require.Equal(t, last, ka.LastAttempt())
						return
					}
					require.NoError(t, got.err)
					require.Equal(t, addrmgr.NetAddressKey(na), got.addr.String())
					require.False(t, ka.LastAttempt().IsZero())
					return
				case <-timer.C:
					t.Fatal("address selection did not finish")
				}
			}
		})
	}
}

func TestConfiguredOutboundReservations(t *testing.T) {
	// Construction runs before the connection manager starts. Reserve
	// configured targets synchronously, but do not dial until Start.
	var calls atomic.Int32
	cm, err := connmgr.New(&connmgr.Config{
		Dial: func(net.Addr) (net.Conn, error) {
			calls.Add(1)
			return nil, errors.New("offline")
		},
	})
	require.NoError(t, err)
	s := &server{connManager: cm}
	t.Cleanup(func() { cm.Stop(); cm.Wait() })
	var requests []*connmgr.ConnReq
	for i := range 8 {
		dst := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18555 + i}
		s.connectOutbound(dst.String(), dst, true)
		req := s.persistentRequest(dst.String())
		require.NotNil(t, req)
		require.NotZero(t, req.ID(), "startup slot not yet reserved")
		requests = append(requests, req)
	}
	require.Zero(t, calls.Load())
	cm.Stop()
	cm.Wait()
	for _, req := range requests {
		require.Equal(t, connmgr.ConnCanceled, req.State())
	}
	require.Zero(t, calls.Load())
}
