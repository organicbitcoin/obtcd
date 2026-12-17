// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/netsync"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Inject chain transitions at the exact handoff from scanning to live
// notifications without relying on the scheduler or a network connection.
type rescanPause struct {
	rpcserverSyncManager
	pause func() chan<- struct{}
}

func (s rescanPause) Pause() chan<- struct{} { return s.pause() }

func newRescanClient(t *testing.T) (*wsClient, *btcjson.RescanCmd) {
	t.Helper()
	s := newPreviewRPC(t, 3, 0)
	s.ntfnMgr = newWsNotificationManager(s)
	s.ntfnMgr.queueNotification = make(chan interface{}, 4)
	client := &wsClient{server: s, quit: make(chan struct{}), ntfnChan: make(chan []byte, 4)}
	first, err := s.cfg.Chain.BlockHashByHeight(1)
	require.NoError(t, err)
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), s.cfg.ChainParams)
	require.NoError(t, err)
	cmd := btcjson.NewRescanCmd(first.String(), []string{addr.String()}, nil, nil)

	return client, cmd
}

func checkRescanPauses(t *testing.T, client *wsClient, wantPauses int, onPause func(*wsClient)) {
	t.Helper()
	s := client.server
	var guard chan struct{}
	var pauses int
	checkResumed := func() {
		t.Helper()
		if guard != nil {
			select {
			case _, open := <-guard:
				require.False(t, open)
			default:
				t.Fatal("rescan left the sync manager paused")
			}
		}
	}
	t.Cleanup(func() {
		checkResumed()
		require.Equal(t, wantPauses, pauses)
	})
	s.cfg.SyncMgr = rescanPause{pause: func() chan<- struct{} {
		checkResumed()
		pauses++
		require.LessOrEqual(t, pauses, wantPauses, "unexpected retry after reaching the tip")
		require.Empty(t, s.ntfnMgr.queueNotification)
		if pauses == 1 && onPause != nil {
			onPause(client)
		}
		guard = make(chan struct{})
		return guard
	}}
}

func nextRescanNotification(t *testing.T, c *wsClient) interface{} {
	t.Helper()
	require.NotEmpty(t, c.ntfnChan)
	var req btcjson.Request
	require.NoError(t, json.Unmarshal(<-c.ntfnChan, &req))
	msg, err := btcjson.UnmarshalCmd(&req)
	require.NoError(t, err)
	return msg
}

func TestRescanNotificationHandoff(t *testing.T) {
	for _, tc := range []struct {
		name            string
		pauses          int
		extend, bounded bool
	}{
		{"stable", 1, false, false},
		{"extension", 2, true, false},
		{"explicit end", 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var added *wire.MsgBlock
			client, cmd := newRescanClient(t)
			checkRescanPauses(t, client, tc.pauses, func(c *wsClient) {
				if !tc.extend {
					return
				}
				s := c.server
				addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), s.cfg.ChainParams)
				require.NoError(t, err)
				template, err := s.cfg.Generator.NewBlockTemplate(addr)
				require.NoError(t, err)
				added = template.Block
				processExpiryBlock(t, s, added, true)
			})
			chain := client.server.cfg.Chain
			if tc.bounded {
				end := chain.BestSnapshot().Hash.String()
				cmd.EndBlock = &end
			}
			_, err := handleRescan(client, cmd)
			require.NoError(t, err)
			requests := client.server.ntfnMgr.queueNotification
			last := chain.BestSnapshot().Height
			if tc.bounded {
				require.Empty(t, requests)
				last-- // The end block is exclusive.
			} else {
				require.Len(t, requests, 2)
				spent := (<-requests).(*notificationRegisterSpent)
				addresses := (<-requests).(*notificationRegisterAddr)
				require.Same(t, client, spent.wsc)
				require.Same(t, client, addresses.wsc)
				require.Equal(t, cmd.Addresses, addresses.addrs)
				if tc.extend {
					require.NotNil(t, added)
					tx := added.Transactions[0]
					require.Equal(t, []*wire.OutPoint{{Hash: tx.TxHash()}}, spent.ops)
					recv := nextRescanNotification(t, client).(*btcjson.RecvTxNtfn)
					require.Equal(t, added.BlockHash().String(), recv.Block.Hash)
					require.Equal(t, txHexString(tx), recv.HexTx)
				} else {
					require.Empty(t, spent.ops)
				}
			}
			block, err := chain.BlockByHeight(last)
			require.NoError(t, err)
			require.Equal(t, btcjson.NewRescanFinishedNtfn(block.Hash().String(), last,
				block.MsgBlock().Header.Timestamp.Unix()), nextRescanNotification(t, client))
			require.Empty(t, client.ntfnChan)
		})
	}
}

func TestRescanDetachedTip(t *testing.T) {
	for n, name := range []string{"shorter", "same height", "longer"} {
		t.Run(name, func(t *testing.T) {
			client, cmd := newRescanClient(t)
			checkRescanPauses(t, client, 1, func(c *wsClient) {
				chain := c.server.cfg.Chain
				tip := chain.BestSnapshot()
				require.NoError(t, chain.InvalidateBlock(&tip.Hash))
				for i := range n {
					extendExpiryBranch(t, c.server, uint64(91+i))
				}
				require.False(t, chain.MainChainHasBlock(&tip.Hash))
			})
			_, err := handleRescan(client, cmd)
			require.ErrorIs(t, err, &ErrRescanReorg)
			require.Empty(t, client.server.ntfnMgr.queueNotification)
			require.Empty(t, client.ntfnChan)
		})
	}
	for _, replace := range []bool{false, true} {
		name := "start removed before first range"
		if replace {
			name = "start replaced before first range"
		}
		t.Run(name, func(t *testing.T) {
			client, cmd := newRescanClient(t)
			checkRescanPauses(t, client, 0, nil)
			chain := client.server.cfg.Chain
			tip := chain.BestSnapshot()
			cmd.BeginBlock = tip.Hash.String()
			require.NoError(t, chain.InvalidateBlock(&tip.Hash))
			if replace {
				extendExpiryBranch(t, client.server, 93)
			}
			_, _, err := scanBlockChunks(client, cmd, &rescanKeys{}, tip.Height, math.MaxInt32, &tip.Hash)
			require.ErrorIs(t, err, &ErrRescanReorg)
			require.Empty(t, client.server.ntfnMgr.queueNotification)
			require.Empty(t, client.ntfnChan)
		})
	}
}

func TestRescanCancelledHandoff(t *testing.T) {
	disconnect := func(c *wsClient) { c.disconnected = true; close(c.quit) }
	for _, tc := range []struct {
		name   string
		pauses int
		cancel func(*wsClient)
	}{
		{"before scan", 0, disconnect},
		{"client disconnected", 1, disconnect},
		{"notifications stopped", 1, func(c *wsClient) { c.server.ntfnMgr.Shutdown() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, cmd := newRescanClient(t)
			checkRescanPauses(t, client, tc.pauses, tc.cancel)
			if tc.pauses == 0 {
				tc.cancel(client)
			}
			_, err := handleRescan(client, cmd)
			require.NoError(t, err)
			require.Empty(t, client.server.ntfnMgr.queueNotification)
			require.Empty(t, client.ntfnChan)
		})
	}
}

// There is no receiver for the second watch when the notification manager
// shuts down immediately after accepting the first.
func TestRescanStopBetweenWatches(t *testing.T) {
	client, cmd := newRescanClient(t)
	m := client.server.ntfnMgr
	m.queueNotification = make(chan interface{})
	// The test goroutine drives the first receive and then shuts down
	// the queue. No notification goroutine can consume the second watch.
	sm, err := netsync.New(&netsync.Config{
		Chain: client.server.cfg.Chain, ChainParams: client.server.cfg.ChainParams,
		MaxPeers: 1, DisableCheckpoints: true,
	})
	require.NoError(t, err)
	sm.Start()
	t.Cleanup(func() { require.NoError(t, sm.Stop()) })
	client.server.cfg.SyncMgr = &rpcSyncMgr{syncMgr: sm}
	result := make(chan error, 1)
	go func() { _, err := handleRescan(client, cmd); result <- err }()
	defer close(client.quit)
	select {
	case req := <-m.queueNotification:
		require.IsType(t, (*notificationRegisterSpent)(nil), req)
		m.Shutdown()
	case <-time.After(2 * time.Second):
		t.Fatal("first watch was never queued")
	}
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("rescan did not stop when the notification manager quit")
	}
	// A real handler must be able to service the next request.
	peer := make(chan int32, 1)
	go func() { peer <- sm.SyncPeerID() }()
	select {
	case id := <-peer:
		require.Zero(t, id)
	case <-time.After(2 * time.Second):
		t.Fatal("notification shutdown left the sync manager paused")
	}
	require.Empty(t, client.ntfnChan)
}
