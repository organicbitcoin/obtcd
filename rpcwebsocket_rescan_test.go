// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/netsync"
	"github.com/btcsuite/btcd/txscript"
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
	return newRescanClientOnServer(t, newPreviewRPC(t, 3, 0))
}

func newRescanClientOnServer(t *testing.T, s *rpcServer) (*wsClient, *btcjson.RescanCmd) {
	t.Helper()
	s.ntfnMgr = newWsNotificationManager(s)
	s.ntfnMgr.queueNotification = make(chan interface{}, 4)
	client := &wsClient{server: s, quit: make(chan struct{}), ntfnChan: make(chan []byte, 4),
		ntfnMgrQuit: s.ntfnMgr.quit}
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
			_, _, err := scanBlockChunks(client, cmd.Addresses, &rescanKeys{}, tip.Height, math.MaxInt32, &tip.Hash, nil)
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

// Change the active branch after the range was selected but while the
// first block is being read. The first block remains on the active chain
// unless it is explicitly removed by the test.
func TestRescanRangeTransitions(t *testing.T) {
	for _, tc := range []struct {
		name      string
		remove    int32
		replace   int
		bounded   bool
		wantReorg bool
	}{
		{name: "unread suffix disconnected", remove: 2},
		{name: "unread suffix replaced", remove: 2, replace: 2},
		{name: "scanned parent replaced", remove: 1, replace: 3, wantReorg: true},
		{name: "bounded suffix replaced", remove: 2, replace: 2, bounded: true, wantReorg: true},
		{name: "exclusive end replaced", remove: 3, replace: 1, bounded: true, wantReorg: true},
		{name: "extension past end", replace: 1, bounded: true},
		{name: "extension during read", replace: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db := newRescanViewRPC(t, 3)
			client, cmd := newRescanClientOnServer(t, s)
			chain := s.cfg.Chain
			pauses := 1
			if tc.bounded {
				end := chain.BestSnapshot().Hash.String()
				cmd.EndBlock = &end
			}
			if tc.bounded || tc.wantReorg {
				pauses = 0
			}
			checkRescanPauses(t, client, pauses, nil)
			db.after = func() {
				if tc.remove != 0 {
					hash, err := chain.BlockHashByHeight(tc.remove)
					require.NoError(t, err)
					require.NoError(t, chain.InvalidateBlock(hash))
				}
				for i := range tc.replace {
					extendExpiryBranch(t, s, uint64(i+51))
				}
			}
			_, err := handleRescan(client, cmd)
			require.Nil(t, db.after, "the chain transition did not run")
			if tc.wantReorg {
				require.ErrorIs(t, err, &ErrRescanReorg)
				require.Empty(t, client.ntfnChan)
				require.Empty(t, s.ntfnMgr.queueNotification)
				return
			}
			require.NoError(t, err)
			require.Len(t, s.ntfnMgr.queueNotification, 2*pauses)
			last := chain.BestSnapshot().Height
			if tc.bounded {
				last = 2
			}
			block, err := chain.BlockByHeight(last)
			require.NoError(t, err)
			require.Equal(t, btcjson.NewRescanFinishedNtfn(block.Hash().String(), last,
				block.MsgBlock().Header.Timestamp.Unix()), nextRescanNotification(t, client))
			require.Empty(t, client.ntfnChan)
		})
	}
}

func TestRescanActiveBlockReadFailure(t *testing.T) {
	for _, code := range []database.ErrorCode{database.ErrCorruption, database.ErrBlockNotFound} {
		t.Run(code.String(), func(t *testing.T) {
			s, db := newRescanViewRPC(t, 3)
			client, cmd := newRescanClientOnServer(t, s)
			checkRescanPauses(t, client, 0, nil)
			db.after = func() { db.fail = database.Error{ErrorCode: code, Description: "block read failed"} }
			_, err := handleRescan(client, cmd)
			var rpcErr *btcjson.RPCError
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, btcjson.ErrRPCDatabase, rpcErr.Code)
			require.ErrorContains(t, err, "block read failed")
			require.Empty(t, s.ntfnMgr.queueNotification)
			require.Empty(t, client.ntfnChan)
		})
	}
}

// Stop notification delivery immediately after the first block read.
// Neither rescan API should read another block or publish partial results.
func TestRescanNotificationManagerShutdown(t *testing.T) {
	for _, mode := range []string{"range", "blocks", "last block", "no lookups"} {
		t.Run(mode, func(t *testing.T) {
			s, db := newRescanViewRPC(t, 3)
			client, cmd := newRescanClientOnServer(t, s)
			checkRescanPauses(t, client, 0, nil)
			second, err := s.cfg.Chain.BlockHashByHeight(2)
			require.NoError(t, err)
			after := errors.New("unexpected read after shutdown")
			db.after = func() {
				s.ntfnMgr.Shutdown()
				db.fail = after
			}
			switch mode {
			case "range", "no lookups":
				if mode == "no lookups" {
					cmd.Addresses = nil
					s.ntfnMgr.Shutdown()
					db.fail = after
				}
				result, err := handleRescan(client, cmd)
				require.NoError(t, err)
				require.Nil(t, result)
			default:
				blocks := []string{cmd.BeginBlock, second.String()}
				if mode == "last block" {
					blocks = blocks[:1]
				}
				client.filterData = newWSClientFilter(nil, nil)
				result, err := handleRescanBlocks(client, btcjson.NewRescanBlocksCmd(blocks))
				require.ErrorIs(t, err, ErrClientQuit)
				require.Nil(t, result)
				require.Empty(t, client.filterData.unspent)
			}
			require.ErrorIs(t, db.fail, after)
			require.Empty(t, client.ntfnChan)
			require.Empty(t, s.ntfnMgr.queueNotification)
			require.ErrorIs(t, client.QueueNotification([]byte("event")), ErrClientQuit)
			require.Empty(t, client.ntfnChan)
		})
	}
}

func TestRescanOutpointHandoff(t *testing.T) {
	s, _ := newMempoolRPC(t, 3)
	chain := s.cfg.Chain
	first, err := chain.BlockByHeight(1)
	require.NoError(t, err)
	funding := *first.Transactions()[0].Hash()
	template, err := s.cfg.Generator.NewBlockTemplate(nil)
	require.NoError(t, err)
	spend := wire.NewMsgTx(1)
	spend.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: funding}, nil, nil))
	spend.AddTxOut(wire.NewTxOut(900, []byte{txscript.OP_TRUE}))
	spend.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))
	require.NoError(t, template.Block.AddTransaction(spend))
	require.Nil(t, proposeExpiryBlock(t, s, template.Block))
	processExpiryBlock(t, s, template.Block, true)
	tip, err := chain.BlockByHeight(template.Height)
	require.NoError(t, err)

	client, cmd := newRescanClientOnServer(t, s)
	checkRescanPauses(t, client, 1, nil)
	cmd.Addresses = nil
	spent := btcjson.OutPoint{Hash: funding.String()}
	live := btcjson.OutPoint{Hash: funding.String(), Index: 1}
	cmd.OutPoints = []btcjson.OutPoint{spent, live, spent, live}
	end := tip.Hash().String()
	cmd.EndBlock = &end
	_, err = handleRescan(client, cmd)
	require.NoError(t, err)
	marker := nextRescanNotification(t, client).(*btcjson.RescanFinishedNtfn)
	require.Equal(t, tip.Height()-1, marker.Height)
	require.Empty(t, client.ntfnChan)
	require.Empty(t, s.ntfnMgr.queueNotification)

	// Resume at the excluded block. The spent input is reported once.
	// Only the other output should be registered for future updates.
	cmd.BeginBlock, cmd.EndBlock = end, nil
	_, err = handleRescan(client, cmd)
	require.NoError(t, err)
	require.Equal(t, btcjson.NewRedeemingTxNtfn(txHexString(spend), blockDetails(tip, 1)),
		nextRescanNotification(t, client))
	marker = nextRescanNotification(t, client).(*btcjson.RescanFinishedNtfn)
	require.Equal(t, end, marker.Hash)
	require.Empty(t, client.ntfnChan)
	require.Len(t, s.ntfnMgr.queueNotification, 2)
	watch := (<-s.ntfnMgr.queueNotification).(*notificationRegisterSpent)
	require.Equal(t, []*wire.OutPoint{{Hash: funding, Index: 1}}, watch.ops)
	require.Empty(t, (<-s.ntfnMgr.queueNotification).(*notificationRegisterAddr).addrs)
}

func TestRescanUnknownBlockBounds(t *testing.T) {
	client, cmd := newRescanClient(t)
	checkRescanPauses(t, client, 0, nil)
	begin := cmd.BeginBlock
	for _, test := range []struct {
		hash string
		code btcjson.RPCErrorCode
	}{
		{"unknown", btcjson.ErrRPCDecodeHexString},
		{chainhash.Hash{}.String(), btcjson.ErrRPCBlockNotFound},
	} {
		cmd.BeginBlock, cmd.EndBlock = test.hash, nil
		_, err := handleRescan(client, cmd)
		requireQueryCode(t, err, test.code)
		cmd.BeginBlock, cmd.EndBlock = begin, &test.hash
		_, err = handleRescan(client, cmd)
		requireQueryCode(t, err, test.code)
	}
	require.Empty(t, client.ntfnChan)
	require.Empty(t, client.server.ntfnMgr.queueNotification)
}

func TestRescanFixedRangeInputs(t *testing.T) {
	client, cmd := newRescanClient(t)
	checkRescanPauses(t, client, 0, nil)
	chain := client.server.cfg.Chain
	end := chain.BestSnapshot().Hash.String()
	same := cmd.BeginBlock
	before := client.server.cfg.ChainParams.GenesisHash.String()
	for _, stop := range []string{before, same} {
		cmd.EndBlock = &stop
		_, err := handleRescan(client, cmd)
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, btcjson.ErrRPCInvalidParameter, rpcErr.Code)
	}
	require.Empty(t, client.ntfnChan)

	// A scan without lookups can skip reading transactions, but its
	// completion height must still respect the caller's exclusive end.
	cmd.Addresses = nil
	cmd.EndBlock = &end
	_, err := handleRescan(client, cmd)
	require.NoError(t, err)
	marker := nextRescanNotification(t, client).(*btcjson.RescanFinishedNtfn)
	parent, err := chain.BlockHashByHeight(2)
	require.NoError(t, err)
	require.EqualValues(t, 2, marker.Height)
	require.Equal(t, parent.String(), marker.Hash)
	cmd.EndBlock = nil
	_, err = handleRescan(client, cmd)
	require.NoError(t, err)
	marker = nextRescanNotification(t, client).(*btcjson.RescanFinishedNtfn)
	require.Equal(t, end, marker.Hash)
	require.Empty(t, client.ntfnChan)
	require.Empty(t, client.server.ntfnMgr.queueNotification)
}

// An empty watch set only needs the indexed header for the completion
// marker. A pruned block body is irrelevant even for a historical endpoint.
func TestRescanCompletionWithoutBlockBodies(t *testing.T) {
	s, db := newRescanViewRPC(t, 3)
	client, cmd := newRescanClientOnServer(t, s)
	cmd.Addresses = nil
	checkRescanPauses(t, client, 0, nil)
	tip := s.cfg.Chain.BestSnapshot()
	pruned := database.Error{ErrorCode: database.ErrBlockNotFound, Description: "pruned body"}
	db.fail = pruned
	for _, height := range []int32{3, 2} {
		if height == 2 {
			end := tip.Hash.String()
			cmd.EndBlock = &end
		}
		hash, err := s.cfg.Chain.BlockHashByHeight(height)
		require.NoError(t, err)
		header, err := s.cfg.Chain.HeaderByHash(hash)
		require.NoError(t, err)
		_, err = handleRescan(client, cmd)
		require.NoError(t, err)
		require.Equal(t, btcjson.NewRescanFinishedNtfn(hash.String(), height, header.Timestamp.Unix()),
			nextRescanNotification(t, client))
		require.ErrorIs(t, db.fail, pruned)
		require.Empty(t, client.ntfnChan)
	}
	require.Empty(t, s.ntfnMgr.queueNotification)
}

func TestRescanFixedRangeRemoved(t *testing.T) {
	client, cmd := newRescanClient(t)
	checkRescanPauses(t, client, 0, nil)
	chain := client.server.cfg.Chain
	end := chain.BestSnapshot()
	stop := end.Hash.String()
	cmd.EndBlock = &stop
	start, err := chain.BlockHashByHeight(1)
	require.NoError(t, err)
	require.NoError(t, chain.InvalidateBlock(start))
	_, _, err = scanBlockChunks(client, cmd.Addresses, &rescanKeys{}, 1, end.Height, start, nil)
	require.ErrorIs(t, err, &ErrRescanReorg)
	require.Empty(t, client.ntfnChan)
}

func TestRescanDetachedDuringRead(t *testing.T) {
	for _, first := range []bool{true, false} {
		name := "replace unread suffix"
		if first {
			name = "replace begin block"
		}
		t.Run(name, func(t *testing.T) {
			s, db := newRescanViewRPC(t, 0)
			if !first {
				extendExpiryBranch(t, s, 91)
			}
			addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), s.cfg.ChainParams)
			require.NoError(t, err)
			tpl, err := s.cfg.Generator.NewBlockTemplate(addr)
			require.NoError(t, err)
			processExpiryBlock(t, s, tpl.Block, true)
			detached := tpl.Block.BlockHash()
			client, cmd := newRescanClientOnServer(t, s)
			var replacement *wire.MsgBlock
			replace := func() {
				require.NoError(t, s.cfg.Chain.InvalidateBlock(&detached))
				replacement = extendExpiryBranch(t, s, 92)
			}
			if first {
				db.after = replace
				checkRescanPauses(t, client, 0, nil)
			} else {
				db.after = func() { db.after = replace }
				checkRescanPauses(t, client, 1, nil)
			}
			_, err = handleRescan(client, cmd)
			require.NotNil(t, replacement)
			if first {
				require.ErrorIs(t, err, &ErrRescanReorg)
				require.Empty(t, s.ntfnMgr.queueNotification)
			} else {
				require.NoError(t, err)
				require.Equal(t, btcjson.NewRescanFinishedNtfn(replacement.BlockHash().String(),
					2, replacement.Header.Timestamp.Unix()), nextRescanNotification(t, client))
			}
			// A wallet must never receive the payment removed during I/O.
			require.Empty(t, client.ntfnChan)
		})
	}
}

func TestRescanChunkProgress(t *testing.T) {
	client, cmd := newRescanClient(t)
	checkRescanPauses(t, client, 0, nil)
	chain := client.server.cfg.Chain
	begin, err := chain.BlockHashByHeight(1)
	require.NoError(t, err)
	scan := func(ticks int) (*btcutil.Block, *chainhash.Hash, error) {
		progress := make(chan time.Time, ticks)
		for range ticks {
			progress <- time.Unix(1, 0)
		}
		return scanBlockChunks(client, cmd.Addresses, &rescanKeys{}, 1, 3, begin, progress)
	}
	for ticks := range 3 {
		last, hash, err := scan(ticks)
		require.NoError(t, err)
		require.EqualValues(t, 2, last.Height())
		require.Equal(t, last.Hash(), hash)
		for i := range ticks {
			h := int32(i + 1)
			block, err := chain.BlockByHeight(h)
			require.NoError(t, err)
			require.Equal(t, btcjson.NewRescanProgressNtfn(block.Hash().String(),
				h, block.MsgBlock().Header.Timestamp.Unix()), nextRescanNotification(t, client))
		}
		require.Empty(t, client.ntfnChan)
	}

	// A disconnect at the progress send cannot produce a completed range.
	client.disconnected = true
	last, hash, err := scan(1)
	require.NoError(t, err)
	require.Nil(t, last)
	require.Nil(t, hash)
	require.Empty(t, client.ntfnChan)
}
