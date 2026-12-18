// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/connmgr"
	"github.com/stretchr/testify/require"
)

// Use the RPC adapter and the server's serialized query path with a
// dialer that leaves every persistent target offline.
func offlineTargetRPC(t *testing.T) *rpcServer {
	t.Helper()
	saved := cfg
	cfg = &config{MaxPeers: 8, lookup: func(host string) ([]net.IP, error) {
		if host == "node.invalid" {
			return []net.IP{net.ParseIP("127.0.0.1")}, nil
		}
		return nil, errors.New("no test address")
	}}
	t.Cleanup(func() { cfg = saved })
	cm, err := connmgr.New(&connmgr.Config{
		RetryDuration: time.Hour,
		Dial:          func(net.Addr) (net.Conn, error) { return nil, errors.New("offline") },
	})
	require.NoError(t, err)
	cm.Start()
	s := &server{connManager: cm, query: make(chan interface{}), quit: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		state := &peerState{}
		for {
			select {
			case q := <-s.query:
				s.handleQuery(state, q)
			case <-s.quit:
				return
			}
		}
	}()
	t.Cleanup(func() { close(s.quit); <-done; cm.Stop(); cm.Wait() })
	return &rpcServer{cfg: rpcserverConfig{
		ChainParams: &chaincfg.ObtcRegTestParams,
		ConnMgr:     &rpcConnManager{server: s},
	}}
}

func TestOfflinePersistentTargets(t *testing.T) {
	for _, event := range []string{"list", "remove", "duplicate", "one-shot", "alias", "default-port", "ipv6", "dns", "filter", "re-add"} {
		t.Run(event, func(t *testing.T) {
			s := offlineTargetRPC(t)
			call := func(addr string, cmd btcjson.AddNodeSubCmd) error {
				_, err := handleAddNode(s, &btcjson.AddNodeCmd{Addr: addr, SubCmd: cmd}, nil)
				return err
			}
			list := func(filter *string) []string {
				t.Helper()
				result, err := handleGetAddedNodeInfo(s, &btcjson.GetAddedNodeInfoCmd{Node: filter}, nil)
				require.NoError(t, err)
				return result.([]string)
			}
			const ip = "127.0.0.1:18602"
			const host = "node.invalid:18602"
			addr := ip
			switch event {
			case "alias", "dns":
				addr = host
			case "default-port":
				addr = "127.0.0.1"
			case "ipv6":
				addr = "[::1]:18602"
			}
			require.NoError(t, call(addr, "add"))
			switch event {
			case "list", "ipv6":
				require.Equal(t, []string{addr}, list(nil))
			case "remove", "re-add":
				require.NoError(t, call(addr, "remove"))
				require.Empty(t, list(nil))
				require.Error(t, call(addr, "remove"))
				if event == "re-add" {
					require.NoError(t, call(addr, "add"))
					require.Equal(t, []string{addr}, list(nil))
				}
			case "duplicate":
				require.Error(t, call(addr, "add"))
			case "one-shot":
				require.Error(t, call(addr, "onetry"))
			case "alias":
				require.Error(t, call(ip, "add"))
				require.Equal(t, []string{host}, list(nil))
				require.NoError(t, call(ip, "remove"))
				require.Empty(t, list(nil))
			case "default-port":
				require.Equal(t, []string{net.JoinHostPort(addr, s.cfg.ChainParams.DefaultPort)}, list(&addr))
				require.NoError(t, call(addr, "remove"))
			case "dns":
				result, err := handleGetAddedNodeInfo(s, &btcjson.GetAddedNodeInfoCmd{DNS: true}, nil)
				require.NoError(t, err)
				info := result.([]*btcjson.GetAddedNodeInfoResult)
				require.Len(t, info, 1)
				require.Equal(t, host, info[0].AddedNode)
				require.False(t, *info[0].Connected)
				require.Equal(t, []btcjson.GetAddedNodeInfoResultAddr{
					{Address: "127.0.0.1", Connected: "false"},
				}, *info[0].Addresses)
			case "filter":
				other := "127.0.0.1:18603"
				require.NoError(t, call(other, "add"))
				require.Equal(t, []string{ip, other}, list(nil))
				require.Equal(t, []string{ip}, list(&addr))
				require.NoError(t, call(other, "remove"))
				_, err := handleGetAddedNodeInfo(s, &btcjson.GetAddedNodeInfoCmd{Node: &other}, nil)
				require.Error(t, err)
				require.Equal(t, btcjson.ErrRPCClientNodeNotAdded, err.(*btcjson.RPCError).Code)
			}
		})
	}
}

// Outbound ports must be usable by the remote peer. Reject invalid
// targets before a persistent request can enter the retry loop.
func TestOutboundTargetPorts(t *testing.T) {
	for _, tc := range []struct {
		port  string
		valid bool
	}{
		{"0", false}, {"1", true}, {"65535", true}, {"65536", false},
		{"-1", false}, {"+1", false}, {"", false}, {"abc", false},
	} {
		t.Run("port-"+tc.port, func(t *testing.T) {
			s := offlineTargetRPC(t)
			for _, host := range []string{"127.0.0.1", "::1", "node.invalid"} {
				addr := net.JoinHostPort(host, tc.port)
				_, err := handleAddNode(s, &btcjson.AddNodeCmd{Addr: addr, SubCmd: "add"}, nil)
				if tc.valid {
					require.NoError(t, err)
					require.NoError(t, s.cfg.ConnMgr.RemoveByAddr(addr))
				} else {
					require.Error(t, err)
					require.Equal(t, btcjson.ErrRPCInvalidParameter, err.(*btcjson.RPCError).Code)
				}
				require.Empty(t, s.cfg.ConnMgr.PersistentPeers())
			}
		})
	}
}
