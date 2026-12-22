// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/websocket"
	"github.com/stretchr/testify/require"
)

// Two clients subscribe at different points in an actual branch switch.
// Read the next expected event instead of sleeping to check for silence.
func TestWebsocketChainTransitions(t *testing.T) {
	saved := cfg
	t.Cleanup(func() { cfg = saved })
	cfg = &config{ObtcRegTest: true, RPCMaxWebsockets: 2, RPCMaxConcurrentReqs: 1}
	fixture := newPreviewRPC(t, 5, 0)
	s, err := newRPCServer(&fixture.cfg)
	require.NoError(t, err)
	s.Start()
	defer s.Stop()
	chain := s.cfg.Chain
	blocks := make(map[int32]*btcutil.Block)
	for i := int32(3); i <= 5; i++ {
		blocks[i], err = chain.BlockByHeight(i)
		require.NoError(t, err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Upgrade(w, r, nil, 0, 0)
		if err != nil {
			t.Error(err)
			return
		}
		s.WebsocketHandler(conn, r.RemoteAddr, true, true)
	}))
	defer server.Close()
	const timeout = 5 * time.Second
	dial := func() *websocket.Conn {
		t.Helper()
		d := websocket.Dialer{HandshakeTimeout: timeout}
		c, _, err := d.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
		require.NoError(t, err)
		return c
	}
	first, second := dial(), dial()
	defer first.Close()
	defer second.Close()
	// Send subscription changes and a query through the same batch so
	// both the websocket-specific and ordinary RPC paths are exercised.
	batch := func(c *websocket.Conn, height int32, options ...interface{}) {
		t.Helper()
		var cmds []json.RawMessage
		for i, cmd := range append(options, btcjson.NewGetBlockCountCmd()) {
			data, err := btcjson.MarshalCmd(btcjson.RpcVersion2, i+1, cmd)
			require.NoError(t, err)
			cmds = append(cmds, data)
		}
		require.NoError(t, c.SetWriteDeadline(time.Now().Add(timeout)))
		require.NoError(t, c.WriteJSON(cmds))
		var replies []struct {
			ID     int
			Result json.RawMessage
			Error  *btcjson.RPCError
		}
		require.NoError(t, c.SetReadDeadline(time.Now().Add(timeout)))
		require.NoError(t, c.ReadJSON(&replies))
		require.Len(t, replies, len(cmds))
		for i, reply := range replies {
			require.Equal(t, i+1, reply.ID)
			require.Nil(t, reply.Error)
		}
		var actual int32
		require.NoError(t, json.Unmarshal(replies[len(replies)-1].Result, &actual))
		require.Equal(t, height, actual)
	}
	events := func(c *websocket.Conn, connected bool, heights ...int32) {
		t.Helper()
		for _, h := range heights {
			block := blocks[h]
			var header bytes.Buffer
			require.NoError(t, block.MsgBlock().Header.Serialize(&header))
			encoded := hex.EncodeToString(header.Bytes())
			timestamp := block.MsgBlock().Header.Timestamp.Unix()
			hash := block.Hash().String()
			expected := []interface{}{
				btcjson.NewBlockDisconnectedNtfn(hash, h, timestamp),
				btcjson.NewFilteredBlockDisconnectedNtfn(h, encoded),
			}
			if connected {
				expected = []interface{}{
					btcjson.NewBlockConnectedNtfn(hash, h, timestamp),
					btcjson.NewFilteredBlockConnectedNtfn(h, encoded, nil),
				}
			}
			for _, want := range expected {
				require.NoError(t, c.SetReadDeadline(time.Now().Add(timeout)))
				var raw btcjson.Request
				require.NoError(t, c.ReadJSON(&raw))
				require.Nil(t, raw.ID)
				got, err := btcjson.UnmarshalCmd(&raw)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
		}
	}

	start, stop := btcjson.NewNotifyBlocksCmd(), btcjson.NewStopNotifyBlocksCmd()
	batch(first, 5, start, start)
	batch(second, 5, start, stop, stop)
	require.Equal(t, 2, s.ntfnMgr.NumClients())
	branch := blocks[4].Hash()
	require.NoError(t, chain.InvalidateBlock(branch))
	events(first, false, 5, 4)
	batch(first, 3, stop)
	batch(second, 3, start)
	require.NoError(t, chain.ReconsiderBlock(branch))
	events(second, true, 4, 5)
	batch(first, 5, start)
	require.NoError(t, chain.InvalidateBlock(blocks[5].Hash()))
	for _, c := range []*websocket.Conn{first, second} {
		events(c, false, 5)
		batch(c, 4)
	}

	// Stop while both sockets and their subscriptions are still active.
	require.NoError(t, s.Stop())
	for _, c := range []*websocket.Conn{first, second} {
		require.NoError(t, c.SetReadDeadline(time.Now().Add(timeout)))
		_, _, err := c.ReadMessage()
		require.Error(t, err)
		if netErr, ok := err.(net.Error); ok {
			require.False(t, netErr.Timeout())
		}
	}
	require.Zero(t, s.ntfnMgr.NumClients())
}
