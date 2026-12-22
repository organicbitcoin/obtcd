// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"math"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/netsync"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Use a local regression chain with one unique output per height. Attach
// the sync manager after building it so the fixture needs no remote peers.
func newResponseServer(t *testing.T, height int, filters bool) (*server, []chainhash.Hash) {
	t.Helper()
	previous := cfg
	cfg = &config{TrickleInterval: 10 * time.Millisecond, BanThreshold: 100}
	t.Cleanup(func() { cfg = previous })
	p := chaincfg.RegressionNetParams
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "responses"), p.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	s := &server{chainParams: &p, db: db, relayInv: make(chan relayMsg, 4), quit: make(chan struct{}), txMemPool: &mempool.TxPool{}, services: wire.SFNodeNetwork | wire.SFNodeWitness,
		cfCheckptCaches: make(map[wire.FilterType][]cfHeaderKV)}
	options := &blockchain.Config{DB: db, ChainParams: &p, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20}
	if filters {
		s.services |= wire.SFNodeCF
		s.cfIndex = indexers.NewCfIndex(db, &p)
		options.IndexManager = indexers.NewManager(db, []indexers.Indexer{s.cfIndex})
	}
	s.chain, err = blockchain.New(options)
	require.NoError(t, err)
	hashes := make([]chainhash.Hash, height+1)
	hashes[0] = *p.GenesisHash
	start := time.Now().Truncate(time.Second).Add(-time.Duration(height+1) * time.Second)
	for i := 1; i <= height; i++ {
		script, err := txscript.NewScriptBuilder().AddInt64(int64(i)).AddOp(txscript.OP_0).Script()
		require.NoError(t, err)
		tx := wire.NewMsgTx(1)
		tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: math.MaxUint32}, script, nil))
		tx.AddTxOut(wire.NewTxOut(1, []byte{2, byte(i), byte(i >> 8), txscript.OP_DROP, txscript.OP_TRUE}))
		block := btcutil.NewBlock(&wire.MsgBlock{Header: wire.BlockHeader{Version: 4,
			PrevBlock: hashes[i-1], MerkleRoot: tx.TxHash(), Timestamp: start.Add(time.Duration(i) * time.Second), Bits: p.PowLimitBits},
			Transactions: []*wire.MsgTx{tx}})
		main, orphan, err := s.chain.ProcessBlock(block, blockchain.BFNoPoWCheck)
		require.NoError(t, err, "height %d", i)
		require.True(t, main && !orphan)
		hashes[i] = *block.Hash()
	}
	s.syncManager, err = netsync.New(&netsync.Config{Chain: s.chain, ChainParams: &p,
		TxMemPool: s.txMemPool, MaxPeers: 2, PeerNotifier: s, DisableCheckpoints: true})
	require.NoError(t, err)
	s.syncManager.Start()
	t.Cleanup(func() { require.NoError(t, s.syncManager.Stop()) })
	require.Equal(t, height > 0, s.syncManager.IsCurrent())
	return s, hashes
}

// A ping following each request is the end marker for the response.
// This also tests absence of a reply without waiting for a quiet period.
type responsePeer struct {
	local    *serverPeer
	request  *peer.Peer
	events   chan wire.Message
	sequence uint64
}

func connectResponsePeer(t *testing.T, s *server) *responsePeer {
	t.Helper()
	return connectResponsePeerVersion(t, s, peer.MaxProtocolVersion)
}

func connectResponsePeerVersion(t *testing.T, s *server, version uint32) *responsePeer {
	t.Helper()
	sp := newServerPeer(s, false)
	local := newPeerConfig(sp)
	local.AllowSelfConns = true
	// The test pair is already assigned a chain and a sync manager.
	// Use normal data listeners without adding either peer to discovery.
	local.Listeners.OnVersion = nil
	local.Listeners.OnVerAck = nil
	fixture := &responsePeer{local: sp, events: make(chan wire.Message, wire.MaxGetCFiltersReqRange+16)}
	stopped := make(chan struct{})
	remote := &peer.Config{ChainParams: s.chainParams, UserAgentName: "chain-response-test",
		ProtocolVersion:  version,
		UsingV2Conn:      local.UsingV2Conn,
		UserAgentVersion: "1.0", Services: s.services, AllowSelfConns: true,
		TrickleInterval: time.Millisecond, DisableStallHandler: true,
		Listeners: peer.MessageListeners{OnRead: func(_ *peer.Peer, _ int, m wire.Message, err error) {
			if err != nil {
				return
			}
			switch m.(type) {
			case *wire.MsgAddr, *wire.MsgAddrV2, *wire.MsgInv, *wire.MsgHeaders, *wire.MsgBlock, *wire.MsgNotFound, *wire.MsgTx,
				*wire.MsgMerkleBlock, *wire.MsgCFilter, *wire.MsgCFHeaders, *wire.MsgCFCheckpt, *wire.MsgPong:
				select {
				case fixture.events <- m:
				case <-stopped:
				}
			}
		}}}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { require.NoError(t, ln.Close()) }()
	sp.Peer = peer.NewInboundPeer(local)
	fixture.request, err = peer.NewOutboundPeer(remote, ln.Addr().String())
	require.NoError(t, err)
	dial, err := net.DialTimeout("tcp4", ln.Addr().String(), 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := dial.Close(); err != nil {
			require.ErrorIs(t, err, net.ErrClosed)
		}
	})
	incoming, err := ln.Accept()
	require.NoError(t, err)
	t.Cleanup(func() {
		close(stopped)
		sp.Disconnect()
		fixture.request.Disconnect()
		sp.WaitForDisconnect()
		fixture.request.WaitForDisconnect()
	})
	sp.AssociateConnection(incoming)
	fixture.request.AssociateConnection(dial)
	require.Eventually(t, func() bool { return sp.VerAckReceived() && fixture.request.VerAckReceived() }, 5*time.Second, time.Millisecond)
	return fixture
}

func (c *responsePeer) exchange(t *testing.T, msg wire.Message) []wire.Message {
	t.Helper()
	c.sequence++
	c.request.QueueMessage(msg, nil)
	c.request.QueueMessage(wire.NewMsgPing(c.sequence), nil)
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	var replies []wire.Message
	for {
		select {
		case got := <-c.events:
			if pong, ok := got.(*wire.MsgPong); ok {
				if pong.Nonce == c.sequence {
					return replies
				}
				continue
			}
			replies = append(replies, got)
		case <-c.request.DisconnectNotify():
			t.Fatalf("peer disconnected after %s", msg.Command())
		case <-timer.C:
			t.Fatalf("%s timed out after %d replies", msg.Command(), len(replies))
		}
	}
}

func inventoryRequest(kind wire.InvType, hash *chainhash.Hash) *wire.MsgGetData {
	return &wire.MsgGetData{InvList: []*wire.InvVect{wire.NewInvVect(kind, hash)}}
}

func TestServerBlockContinuation(t *testing.T) {
	s, h := newResponseServer(t, wire.MaxBlocksPerMsg+2, false)
	c := connectResponsePeer(t, s)
	get := func(t *testing.T, from, stop, want int) {
		t.Helper()
		msg := wire.NewMsgGetBlocks(&h[stop])
		require.NoError(t, msg.AddBlockLocatorHash(&h[from]))
		got := c.exchange(t, msg)
		if want == 0 {
			require.Empty(t, got)
			return
		}
		require.Len(t, got, 1)
		inv := got[0].(*wire.MsgInv).InvList
		require.Len(t, inv, want)
		for i, iv := range inv {
			require.Equal(t, wire.InvTypeBlock, iv.Type)
			require.Equal(t, h[from+1+i], iv.Hash)
		}
	}
	fetch := func(t *testing.T, index int, more bool) {
		t.Helper()
		got := c.exchange(t, inventoryRequest(wire.InvTypeBlock, &h[index]))
		require.NotEmpty(t, got)
		require.Equal(t, h[index], got[0].(*wire.MsgBlock).BlockHash())
		if more {
			require.Len(t, got, 2)
			require.Equal(t, []*wire.InvVect{wire.NewInvVect(wire.InvTypeBlock, &h[len(h)-1])}, got[1].(*wire.MsgInv).InvList)
		} else {
			require.Equal(t, 1, len(got), "unexpected continuation after height %d", index)
		}
	}
	t.Run("more available", func(t *testing.T) {
		get(t, 0, 502, 500)
		fetch(t, 499, false)
		fetch(t, 500, true)
		fetch(t, 500, false)
	})
	t.Run("explicit stop", func(t *testing.T) { get(t, 0, 500, 500); fetch(t, 500, false) })
	t.Run("exact tip", func(t *testing.T) { get(t, 2, 502, 500); fetch(t, 502, false) })
	t.Run("replaced by short request", func(t *testing.T) { get(t, 0, 502, 500); get(t, 500, 502, 2); fetch(t, 500, false) })
	t.Run("replaced by empty request", func(t *testing.T) { get(t, 0, 502, 500); get(t, 502, 502, 0); fetch(t, 500, false) })
	read, written := s.NetTotals()
	require.Positive(t, read)
	require.Positive(t, written)
}

func TestServerFilterCompleteness(t *testing.T) {
	s, h := newResponseServer(t, 4, true)
	c := connectResponsePeer(t, s)
	req := wire.NewMsgGetCFilters(wire.GCSFilterRegular, 1, &h[4])
	require.Len(t, c.exchange(t, req), 4)
	third, err := s.chain.BlockByHeight(3)
	require.NoError(t, err)
	require.NoError(t, s.db.Update(func(tx database.Tx) error { return s.cfIndex.DisconnectBlock(tx, third, nil) }))
	require.Empty(t, c.exchange(t, req), "a missing filter must not send a partial range")
	require.Empty(t, c.exchange(t, wire.NewMsgGetCFHeaders(wire.GCSFilterRegular, 1, &h[4])))
	require.Empty(t, c.exchange(t, wire.NewMsgGetCFHeaders(wire.GCSFilterRegular, 4, &h[4])))
	require.NoError(t, s.db.Update(func(tx database.Tx) error { return s.cfIndex.ConnectBlock(tx, third, nil) }))
	require.Len(t, c.exchange(t, req), 4)
}

// Counting views distinguishes a complete cache hit from an unnecessary
// empty DB lookup. The server may still be serving earlier replies.
type responseIndexDB struct {
	database.DB
	views atomic.Int32
	fail  atomic.Bool
}

func (db *responseIndexDB) View(fn func(database.Tx) error) error {
	db.views.Add(1)
	if db.fail.Load() {
		return errors.New("filter index read failed")
	}
	return db.DB.View(fn)
}

func TestServerCheckpointCache(t *testing.T) {
	s, h := newResponseServer(t, 2001, true)
	const regular = wire.GCSFilterRegular
	var expected []cfHeaderKV
	for _, i := range []int{1000, 2000} {
		raw, err := s.cfIndex.FilterHeaderByBlockHash(&h[i], regular)
		require.NoError(t, err)
		header, err := chainhash.NewHash(raw)
		require.NoError(t, err)
		expected = append(expected, cfHeaderKV{blockHash: h[i], filterHeader: *header})
	}
	wrapped := &responseIndexDB{DB: s.db}
	s.cfIndex = indexers.NewCfIndex(wrapped, s.chainParams)
	c := connectResponsePeer(t, s)
	fetch := func(t *testing.T, height int) {
		t.Helper()
		msg := wire.NewMsgGetCFCheckpt(regular, &h[height])
		replies := c.exchange(t, msg)
		require.Len(t, replies, 1)
		got := replies[0].(*wire.MsgCFCheckpt)
		require.Equal(t, regular, got.FilterType)
		require.Equal(t, h[height], got.StopHash)
		require.Len(t, got.FilterHeaders, height/wire.CFCheckptInterval)
		for i, header := range got.FilterHeaders {
			require.Equal(t, expected[i].filterHeader, *header)
		}
	}
	cache := func() []cfHeaderKV {
		s.cfCheckptCachesMtx.RLock()
		defer s.cfCheckptCachesMtx.RUnlock()
		return s.cfCheckptCaches[regular]
	}
	set := func(entries []cfHeaderKV) {
		s.cfCheckptCachesMtx.Lock()
		defer s.cfCheckptCachesMtx.Unlock()
		s.cfCheckptCaches[regular] = entries
	}
	t.Run("grow", func(t *testing.T) {
		for _, n := range []int{999, 1000, 1001, 1999, 2000, 2001} {
			fetch(t, n)
		}
		require.Equal(t, expected, cache())
	})
	t.Run("warm shorter prefix", func(t *testing.T) {
		before := wrapped.views.Load()
		wrapped.fail.Store(true)
		defer wrapped.fail.Store(false)
		for _, n := range []int{2001, 1000, 999, 2000} {
			fetch(t, n)
		}
		require.Equal(t, before, wrapped.views.Load())
		require.Equal(t, expected, cache())
	})
	t.Run("same height replacement", func(t *testing.T) {
		initial := []cfHeaderKV{expected[0], {blockHash: h[1999]}}
		set(initial)
		fetch(t, 2000)
		require.Equal(t, expected, cache())
		require.Equal(t, h[1999], initial[1].blockHash)
	})
	t.Run("replace and grow without changing previous reply", func(t *testing.T) {
		initial := make([]cfHeaderKV, 1, 3)
		initial[0] = cfHeaderKV{blockHash: h[999], filterHeader: h[3]}
		before := initial[0]
		set(initial)
		fetch(t, 2001)
		require.Equal(t, expected, cache())
		require.Equal(t, before, initial[0], "old messages may still reference the old backing array")
	})
	t.Run("read failure", func(t *testing.T) {
		set(expected[:1:1])
		wrapped.fail.Store(true)
		defer wrapped.fail.Store(false)
		require.Empty(t, c.exchange(t, wire.NewMsgGetCFCheckpt(regular, &h[2000])))
		require.Equal(t, expected[:1], cache())
	})
}

// Reorganize across height 1,000 using real ffldb index callbacks.
// The old block is still known but is no longer indexed for active queries.
func TestServerFilterReorganization(t *testing.T) {
	s, h := newResponseServer(t, 1000, true)
	c := connectResponsePeer(t, s)
	const regular = wire.GCSFilterRegular
	old := wire.NewMsgGetCFCheckpt(regular, &h[1000])
	before := c.exchange(t, old)
	require.Len(t, before, 1)
	original := *before[0].(*wire.MsgCFCheckpt).FilterHeaders[0]
	tip, err := s.chain.BlockByHeight(1000)
	require.NoError(t, err)
	fork := tip.MsgBlock().Copy()
	fork.Header.Nonce++
	main, orphan, err := s.chain.ProcessBlock(btcutil.NewBlock(fork), blockchain.BFNoPoWCheck)
	require.NoError(t, err)
	require.False(t, main || orphan)
	child := fork.Copy()
	child.Header.PrevBlock = fork.BlockHash()
	child.Header.Timestamp = child.Header.Timestamp.Add(time.Second)
	script, err := txscript.NewScriptBuilder().AddInt64(1001).AddOp(txscript.OP_0).Script()
	require.NoError(t, err)
	child.Transactions[0].TxIn[0].SignatureScript = script
	child.Header.MerkleRoot = child.Transactions[0].TxHash()
	main, orphan, err = s.chain.ProcessBlock(btcutil.NewBlock(child), blockchain.BFNoPoWCheck)
	require.NoError(t, err)
	require.True(t, main && !orphan)
	require.False(t, s.chain.MainChainHasBlock(&h[1000]))
	require.Empty(t, c.exchange(t, old))
	require.Empty(t, c.exchange(t, wire.NewMsgGetCFilters(regular, 999, &h[1000])))
	require.Empty(t, c.exchange(t, wire.NewMsgGetCFHeaders(regular, 999, &h[1000])))
	current := child.BlockHash()
	actual := c.exchange(t, wire.NewMsgGetCFCheckpt(regular, &current))
	require.Len(t, actual, 1)
	updated := *actual[0].(*wire.MsgCFCheckpt).FilterHeaders[0]
	want, err := s.cfIndex.FilterHeaderByBlockHash(&child.Header.PrevBlock, regular)
	require.NoError(t, err)
	require.Equal(t, want, updated[:])
	require.NotEqual(t, original, updated)
	filters := c.exchange(t, wire.NewMsgGetCFilters(regular, 999, &current))
	require.Len(t, filters, 3)
	require.Equal(t, child.Header.PrevBlock, filters[1].(*wire.MsgCFilter).BlockHash)
	headers := c.exchange(t, wire.NewMsgGetCFHeaders(regular, 1001, &current))
	require.Len(t, headers, 1)
	require.Equal(t, updated, headers[0].(*wire.MsgCFHeaders).PrevFilterHeader)
}
