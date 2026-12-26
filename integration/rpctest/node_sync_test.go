// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpctest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/stretchr/testify/require"
)

// syncHarness exercises the typed client and real JSON encoding on loopback.
func syncHarness(t *testing.T, reply func(*btcjson.Request) (any, *btcjson.RPCError)) *Harness {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req btcjson.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		result, rpcErr := reply(&req)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": req.ID, "result": result, "error": rpcErr,
		})
	}))
	t.Cleanup(server.Close)
	client, err := rpcclient.New(&rpcclient.ConnConfig{
		Host: server.Listener.Addr().String(), HTTPPostMode: true,
		DisableTLS: true, User: "test", Pass: "test",
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		client.Shutdown()
		client.WaitForShutdown()
	})
	return &Harness{Client: client}
}

func TestJoinMempoolPermutation(t *testing.T) {
	a, b := (chainhash.Hash{1}).String(), (chainhash.Hash{2}).String()
	harness := func(ids ...string) *Harness {
		var calls atomic.Int32
		return syncHarness(t, func(r *btcjson.Request) (any, *btcjson.RPCError) {
			if r.Method != "getrawmempool" || calls.Add(1) > 1 {
				return nil, btcjson.NewRPCError(-1, "unexpected retry of matching mempools")
			}
			return ids, nil
		})
	}
	err := JoinNodes([]*Harness{harness(a, b), harness(b, a), harness(a, b)}, Mempools)
	require.NoError(t, err)
}

func TestConnectSpecificPeer(t *testing.T) {
	const target = "127.0.0.1:19000"
	to := &Harness{node: &node{config: &nodeConfig{listen: target}}}
	var added atomic.Bool
	var polls atomic.Int32
	from := syncHarness(t, func(r *btcjson.Request) (any, *btcjson.RPCError) {
		switch r.Method {
		case "addnode":
			if len(r.Params) != 2 || string(r.Params[0]) != "\""+target+"\"" ||
				string(r.Params[1]) != "\"add\"" || added.Swap(true) {
				return nil, btcjson.NewRPCError(-1, "invalid addnode")
			}
			return nil, nil
		case "getpeerinfo":
			if !added.Load() {
				return []btcjson.GetPeerInfoResult{}, nil
			}
			if polls.Add(1) == 1 {
				return []btcjson.GetPeerInfoResult{
					{Addr: "127.0.0.1:19001"}, {Addr: target, Inbound: true},
				}, nil
			}
			return []btcjson.GetPeerInfoResult{{Addr: target}}, nil
		}
		return nil, btcjson.NewRPCError(-1, "unexpected method")
	})
	require.NoError(t, ConnectNode(from, to))
	require.EqualValues(t, 2, polls.Load(), "unrelated peer must not count as the target")
}

func TestJoinChainAndMempool(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a, b := (chainhash.Hash{1}).String(), (chainhash.Hash{2}).String()
	node := func(hash string, height int32, ids ...string) *Harness {
		return syncHarness(t, func(r *btcjson.Request) (any, *btcjson.RPCError) {
			switch r.Method {
			case "getbestblock":
				return btcjson.GetBestBlockResult{Hash: hash, Height: height}, nil
			case "getrawmempool":
				return ids, nil
			}
			return nil, btcjson.NewRPCError(-1, "unexpected method")
		})
	}
	first := node(a, 2, a, b)
	for _, other := range []*Harness{node(b, 2, a, a), node(a, 3, b), node(b, 1, b, b)} {
		for _, kind := range []JoinType{Blocks, Mempools} {
			ok, err := nodesMatch(ctx, []*Harness{first, other}, kind)
			require.NoError(t, err)
			require.False(t, ok)
		}
	}
	var attempts atomic.Int32
	catchingUp := syncHarness(t, func(r *btcjson.Request) (any, *btcjson.RPCError) {
		return btcjson.GetBestBlockResult{Hash: a, Height: attempts.Add(1)}, nil
	})
	require.NoError(t, JoinNodesContext(ctx, []*Harness{first, catchingUp}, Blocks))
	require.EqualValues(t, 2, attempts.Load())

	target := chainhash.Hash{1}
	first.wallet = &memWallet{currentHeight: 3, reorgJournal: map[int32]*undoEntry{2: {blockHash: &target}}}
	require.NoError(t, first.waitForWallet(time.Second))
	first.wallet.currentHeight = 1
	require.ErrorIs(t, first.waitForWallet(25*time.Millisecond), context.DeadlineExceeded)
}

func TestNodeSyncErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var calls atomic.Int32
	h := syncHarness(t, func(r *btcjson.Request) (any, *btcjson.RPCError) {
		calls.Add(1)
		return nil, btcjson.NewRPCError(-1, r.Method)
	})
	nodes := []*Harness{h}
	to := &Harness{node: &node{config: &nodeConfig{listen: "127.0.0.1:19000"}}}
	require.ErrorIs(t, JoinNodesContext(ctx, nodes, Blocks), context.Canceled)
	require.ErrorIs(t, ConnectNodeContext(ctx, h, to), context.Canceled)
	require.Error(t, JoinNodes(nil, Mempools))
	require.Error(t, JoinNodes([]*Harness{nil}, Blocks))
	require.Error(t, JoinNodes(nodes, JoinType(10)))
	require.Error(t, ConnectNode(nil, to))
	require.Error(t, ConnectNode(h, nil))
	require.Zero(t, calls.Load())
	require.ErrorContains(t, JoinNodes(nodes, Blocks), "getbestblock")
	require.ErrorContains(t, JoinNodes(nodes, Mempools), "getrawmempool")
	require.ErrorContains(t, ConnectNode(h, to), "addnode")
	require.EqualValues(t, 3, calls.Load())
}

func TestNodeSyncLateReply(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	var calls atomic.Int32
	h := syncHarness(t, func(r *btcjson.Request) (any, *btcjson.RPCError) {
		if calls.Add(1) == 1 {
			cancel()
			select {
			case <-release:
			case <-time.After(5 * time.Second):
				t.Error("join did not release a cancelled wait")
			}
		}
		return []string{}, nil
	})
	nodes := []*Harness{h}
	err := JoinNodesContext(ctx, nodes, Mempools)
	close(release)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, JoinNodes(nodes, Mempools))
	require.EqualValues(t, 2, calls.Load())
}

func TestWaitForWalletReplacement(t *testing.T) {
	old, next := chainhash.Hash{1}, chainhash.Hash{2}
	var calls atomic.Int32
	h := syncHarness(t, func(r *btcjson.Request) (any, *btcjson.RPCError) {
		tip := next
		if calls.Add(1) == 1 {
			tip = old
		}
		return btcjson.GetBestBlockResult{Hash: tip.String(), Height: 1}, nil
	})
	h.wallet = &memWallet{currentHeight: 1, reorgJournal: map[int32]*undoEntry{1: {blockHash: &next}}}
	require.NoError(t, h.waitForWallet(5*time.Second))
	require.EqualValues(t, 2, calls.Load(), "the first sample was from the detached branch")
	h.wallet.reorgJournal[1].blockHash = &old
	require.ErrorIs(t, h.waitForWallet(25*time.Millisecond), context.DeadlineExceeded)
}
