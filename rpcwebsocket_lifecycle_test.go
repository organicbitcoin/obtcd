// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/websocket"
	"github.com/stretchr/testify/require"
)

func newNotificationClient(s *rpcServer) *wsClient {
	return &wsClient{server: s, quit: make(chan struct{}), sendChan: make(chan wsResponse, 1),
		ntfnChan: make(chan []byte, 16), addrRequests: make(map[string]struct{}),
		spentRequests: make(map[wire.OutPoint]struct{})}
}

// Close the transport at the point where work has already started.
func TestWebsocketRPCDisconnect(t *testing.T) {
	t.Run("generate", func(t *testing.T) {
		var client *wsClient
		calls := 0
		s := newGenerationRPC(t, func() (bool, error) {
			calls++
			if calls == 1 {
				client.disconnected = true
				close(client.quit)
			}
			return false, nil
		})
		client = newNotificationClient(s)
		client.serviceRequest(&parsedRPCCmd{jsonrpc: btcjson.RpcVersion1, id: 1, method: "generate", cmd: btcjson.NewGenerateCmd(2)})
		require.Equal(t, 1, calls)
		require.EqualValues(t, 1, s.cfg.Chain.BestSnapshot().Height)
		require.False(t, s.cfg.CPUMiner.IsMining())
		require.Empty(t, client.sendChan)
	})

	t.Run("long poll", func(t *testing.T) {
		s, _ := newLongPollRPC(t)
		client := newNotificationClient(s)
		result, err := handleGetBlockTemplate(s, btcjson.NewGetBlockTemplateCmd(nil), nil)
		require.NoError(t, err)
		id := result.(*btcjson.GetBlockTemplateResult).LongPollID
		request := btcjson.NewGetBlockTemplateCmd(&btcjson.TemplateRequest{LongPollID: id})
		state := s.templateState(true)
		done := make(chan struct{})
		go func() {
			defer close(done)
			client.serviceRequest(&parsedRPCCmd{jsonrpc: btcjson.RpcVersion1, id: 1, method: "getblocktemplate", cmd: request})
		}()
		defer func() {
			// Release the shared waiter even on a failed assertion.
			state.Lock()
			state.notifyLongPollers(&chainhash.Hash{}, time.Time{})
			state.Unlock()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("long poll failed to clean up")
			}
		}()
		require.Eventually(t, func() bool {
			state.Lock()
			defer state.Unlock()
			return len(state.notifyMap) > 0
		}, 5*time.Second, time.Millisecond)
		client.Lock()
		client.disconnected = true
		close(client.quit)
		client.Unlock()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("disconnected websocket still waiting for a block")
		}
		require.Empty(t, client.sendChan)
	})
}

func TestWebsocketStopRegistrations(t *testing.T) {
	for _, reason := range []string{"client disconnected", "server stopped"} {
		t.Run(reason, func(t *testing.T) {
			s := &rpcServer{}
			m := newWsNotificationManager(s)
			s.ntfnMgr = m
			m.queueNotification = make(chan interface{}, 16)
			client := newNotificationClient(s)
			if reason == "client disconnected" {
				close(client.quit)
			} else {
				m.Shutdown()
			}
			m.RegisterBlockUpdates(client)
			m.UnregisterBlockUpdates(client)
			_, err := handleNotifyNewTransactions(client, btcjson.NewNotifyNewTransactionsCmd(nil))
			require.NoError(t, err)
			m.UnregisterNewMempoolTxsUpdates(client)
			require.False(t, m.RegisterSpentRequests(client, nil))
			m.UnregisterSpentRequest(client, &wire.OutPoint{})
			require.False(t, m.RegisterTxOutAddressRequests(client, nil))
			m.UnregisterTxOutAddressRequest(client, "test")
			require.Empty(t, m.queueNotification)
		})
	}
}

func TestWebsocketNotificationOrdering(t *testing.T) {
	s := &rpcServer{cfg: rpcserverConfig{ChainParams: &chaincfg.ObtcRegTestParams}}
	m := newWsNotificationManager(s)
	s.ntfnMgr = m
	m.queueNotification = make(chan interface{}, 16)
	client := newNotificationClient(s)
	msg := wire.NewMsgTx(1)
	msg.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{10}}, nil, nil))
	msg.AddTxOut(wire.NewTxOut(1000, []byte{txscript.OP_TRUE}))
	tx := btcutil.NewTx(msg)
	id := msg.TxHash().String()
	// Queue a mode change behind an unprocessed transaction. The new
	// setting must only affect notifications that follow the change.
	for _, verbose := range []bool{false, true, false} {
		_, err := handleNotifyNewTransactions(client, btcjson.NewNotifyNewTransactionsCmd(&verbose))
		require.NoError(t, err)
		m.NotifyMempoolTx(tx, true)
	}
	m.UnregisterNewMempoolTxsUpdates(client)
	m.NotifyMempoolTx(tx, true)
	m.RegisterBlockUpdates(client)
	block := btcutil.NewBlock(&wire.MsgBlock{Transactions: []*wire.MsgTx{msg}})
	m.NotifyBlockDisconnected(block)
	m.Start()
	defer func() {
		m.Shutdown()
		m.WaitForShutdown()
	}()
	require.Eventually(t, func() bool { return len(client.ntfnChan) >= 5 }, 5*time.Second, time.Millisecond)
	normal := btcjson.NewTxAcceptedNtfn(id, btcutil.Amount(1000).ToBTC())
	require.Equal(t, normal, nextRescanNotification(t, client))
	verbose := nextRescanNotification(t, client)
	require.IsType(t, &btcjson.TxAcceptedVerboseNtfn{}, verbose)
	require.Equal(t, id, verbose.(*btcjson.TxAcceptedVerboseNtfn).RawTx.Txid)
	require.Equal(t, normal, nextRescanNotification(t, client))
	require.IsType(t, &btcjson.BlockDisconnectedNtfn{}, nextRescanNotification(t, client))
	require.IsType(t, &btcjson.FilteredBlockDisconnectedNtfn{}, nextRescanNotification(t, client))
	require.Empty(t, client.ntfnChan)
}

func TestWebsocketShutdownQueues(t *testing.T) {
	t.Run("full client queues", func(t *testing.T) {
		c := newNotificationClient(&rpcServer{})
		c.sendChan = make(chan wsResponse)
		c.ntfnChan = make(chan []byte)
		c.serviceRequestSem = makeSemaphore(1)
		require.True(t, c.serviceRequestSem.acquire(c.quit))
		ack := make(chan bool, 1)
		notified := make(chan error, 1)
		acquired := make(chan bool, 1)
		go c.SendMessage([]byte("reply"), ack)
		go func() { notified <- c.QueueNotification([]byte("event")) }()
		go func() { acquired <- c.serviceRequestSem.acquire(c.quit) }()
		close(c.quit)
		require.Eventually(t, func() bool { return len(ack) == 1 && len(notified) == 1 && len(acquired) == 1 },
			5*time.Second, time.Millisecond)
		require.False(t, <-ack)
		require.ErrorIs(t, <-notified, ErrClientQuit)
		require.False(t, <-acquired)
		c.serviceRequestSem.release()
	})

	t.Run("registration dropped during shutdown", func(t *testing.T) {
		m := newWsNotificationManager(&rpcServer{})
		c := newNotificationClient(m.server)
		registered := make(chan bool, 1)
		go func() { registered <- m.AddClient(c, 1) }()
		select {
		case <-m.queueNotification:
		case <-time.After(5 * time.Second):
			t.Fatal("registration never queued")
		}
		require.Empty(t, registered)
		m.Shutdown()
		select {
		case added := <-registered:
			require.False(t, added)
		case <-time.After(5 * time.Second):
			t.Fatal("registration did not stop with the notification manager")
		}
		require.False(t, m.AddClient(c, 1))
	})
}

// Exercise request dispatch and shutdown over an actual loopback connection.
// The server must join request goroutines before releasing a client.
func TestWebsocketLongPollTransport(t *testing.T) {
	for _, tc := range []struct {
		name       string
		batch      bool
		stopServer bool
	}{
		{"client closes", false, false},
		{"server stops", false, true},
		{"server stops during batch", true, true},
		{"client closes during batch", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newLongPollRPC(t)
			cfg.RPCMaxWebsockets = 2
			cfg.RPCMaxConcurrentReqs = 1
			if tc.batch {
				cfg.RPCMaxConcurrentReqs = 0 // Zero also allows a single request.
			}
			s.ntfnMgr = newWsNotificationManager(s)
			m := s.ntfnMgr
			m.Start()
			stop := sync.OnceFunc(func() {
				m.Shutdown()
				m.WaitForShutdown()
			})
			defer stop()
			finished := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(finished)
				conn, err := websocket.Upgrade(w, r, nil, 0, 0)
				if err != nil {
					t.Error(err)
					return
				}
				s.WebsocketHandler(conn, r.RemoteAddr, true, true)
			}))
			defer server.Close()
			dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
			conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			require.NoError(t, err)
			defer func() {
				conn.Close()
				stop()
				select {
				case <-finished:
				case <-time.After(5 * time.Second):
					t.Error("websocket handler still running during cleanup")
				}
			}()
			send := func(cmd interface{}) {
				t.Helper()
				payload, err := btcjson.MarshalCmd(btcjson.RpcVersion2, 1, cmd)
				require.NoError(t, err)
				if tc.batch {
					payload, err = json.Marshal([]json.RawMessage{payload})
					require.NoError(t, err)
				}
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, payload))
			}
			send(btcjson.NewGetBlockCountCmd())
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			_, reply, err := conn.ReadMessage()
			require.NoError(t, err)
			var response btcjson.Response
			if tc.batch {
				var replies []btcjson.Response
				require.NoError(t, json.Unmarshal(reply, &replies))
				require.Len(t, replies, 1)
				response = replies[0]
			} else {
				require.NoError(t, json.Unmarshal(reply, &response))
			}
			require.Nil(t, response.Error)
			require.Equal(t, "1", string(response.Result))
			require.Equal(t, 1, m.NumClients())
			result, err := handleGetBlockTemplate(s, btcjson.NewGetBlockTemplateCmd(nil), nil)
			require.NoError(t, err)
			id := result.(*btcjson.GetBlockTemplateResult).LongPollID
			state := s.templateState(true)
			defer func() {
				state.Lock()
				state.notifyLongPollers(&chainhash.Hash{}, time.Time{})
				state.Unlock()
			}()
			send(btcjson.NewGetBlockTemplateCmd(&btcjson.TemplateRequest{LongPollID: id}))
			require.Eventually(t, func() bool {
				state.Lock()
				defer state.Unlock()
				return len(state.notifyMap) > 0
			}, 5*time.Second, time.Millisecond)
			if tc.stopServer {
				stop()
			} else {
				require.NoError(t, conn.Close())
			}
			select {
			case <-finished:
			case <-time.After(5 * time.Second):
				t.Fatal("websocket handler did not finish")
			}
			require.Eventually(t, func() bool { return m.NumClients() == 0 }, 5*time.Second, time.Millisecond)
		})
	}
}

func TestWebsocketRequestLimit(t *testing.T) {
	for _, limit := range []int{0, 1, 3} {
		slots := makeSemaphore(limit)
		want := max(1, limit)
		require.Equal(t, want, cap(slots))
		quit := make(chan struct{})
		for range want {
			require.True(t, slots.acquire(quit))
		}
		close(quit)
		require.False(t, slots.acquire(quit))
		for range want {
			slots.release()
		}
		// Even a free slot must not dispatch another request once closed.
		for range 10 {
			require.False(t, slots.acquire(quit))
		}
		require.Empty(t, slots)
	}
}

func TestWebsocketNotificationShutdown(t *testing.T) {
	s := &rpcServer{}
	m := newWsNotificationManager(s)
	s.ntfnMgr = m
	old := cfg
	cfg = &config{RPCMaxConcurrentReqs: 1}
	t.Cleanup(func() { cfg = old })
	// The first notification fills the queue. With no receiver, sending
	// the filtered notification can only finish on shutdown.
	client, err := newWebsocketClient(s, nil, "local", true, true)
	require.NoError(t, err)
	require.Equal(t, 1, cap(client.ntfnChan))
	defer close(client.quit)
	m.Start()
	stop := sync.OnceFunc(m.Shutdown)
	defer stop()
	m.RegisterBlockUpdates(client)
	m.NotifyBlockDisconnected(btcutil.NewBlock(&wire.MsgBlock{}))
	require.Eventually(t, func() bool { return len(client.ntfnChan) == 1 }, 5*time.Second, time.Millisecond)
	stop()
	done := make(chan struct{})
	go func() {
		m.WaitForShutdown()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("notification manager stuck behind an unread event")
	}
	require.IsType(t, &btcjson.BlockDisconnectedNtfn{}, nextRescanNotification(t, client))
}

// Have all connections finish the upgrade before admitting any of them.
// Hold the successful connections open until every request has a result.
func TestWebsocketClientSlots(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
	}{
		{"disabled", 0}, {"one", 1}, {"several", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newLongPollRPC(t)
			cfg.RPCMaxWebsockets = tc.limit
			m := newWsNotificationManager(s)
			s.ntfnMgr = m
			m.Start()
			const clients = 6
			start := make(chan struct{}, clients)
			var handlers sync.WaitGroup
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handlers.Add(1)
				defer handlers.Done()
				conn, err := websocket.Upgrade(w, r, nil, 0, 0)
				if err != nil {
					t.Error(err)
					return
				}
				<-start
				s.WebsocketHandler(conn, r.RemoteAddr, true, true)
			}))
			defer func() {
				close(start)
				m.Shutdown()
				m.WaitForShutdown()
				server.Close()
				handlers.Wait()
			}()
			dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
			request, err := btcjson.MarshalCmd(btcjson.RpcVersion2, 1, btcjson.NewGetBlockCountCmd())
			require.NoError(t, err)
			// Repeat after all clients disconnect to check slot reuse.
			for range 2 {
				var connections []*websocket.Conn
				for range clients {
					conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
					require.NoError(t, err)
					defer conn.Close()
					connections = append(connections, conn)
					require.NoError(t, conn.WriteMessage(websocket.TextMessage, request))
				}
				for range connections {
					start <- struct{}{}
				}
				accepted := 0
				for _, conn := range connections {
					require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
					_, msg, err := conn.ReadMessage()
					if err != nil {
						require.False(t, os.IsTimeout(err), "client was left waiting for admission")
						continue
					}
					var reply btcjson.Response
					require.NoError(t, json.Unmarshal(msg, &reply))
					require.Nil(t, reply.Error)
					require.Equal(t, "1", string(reply.Result))
					accepted++
				}
				require.Equal(t, tc.limit, accepted)
				require.Equal(t, tc.limit, m.NumClients())
				for _, conn := range connections {
					conn.Close()
				}
				require.Eventually(t, func() bool { return m.NumClients() == 0 }, 5*time.Second, time.Millisecond)
			}
		})
	}
}

func TestWebsocketStopDisconnect(t *testing.T) {
	s := &rpcServer{requestProcessShutdown: make(chan struct{}, 1), quit: make(chan int)}
	client := newNotificationClient(s)
	cmd := &parsedRPCCmd{jsonrpc: btcjson.RpcVersion2, id: 1, method: "stop", cmd: btcjson.NewStopCmd()}
	client.serviceRequest(cmd)
	reply := <-client.sendChan
	require.NotNil(t, reply.doneChan)
	// Disconnect before the writer can acknowledge the queued reply.
	close(client.quit)
	client.WaitForShutdown()
	select {
	case <-s.RequestedProcessShutdown():
	default:
		t.Fatal("an accepted stop was lost on disconnect")
	}
	select {
	case reply.doneChan <- false:
	default:
		t.Fatal("late write completion would have blocked the output handler")
	}
}
