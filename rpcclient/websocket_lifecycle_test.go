// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func wsConfig(server *httptest.Server) *ConnConfig {
	return &ConnConfig{
		Host: strings.TrimPrefix(server.URL, "http://"), Endpoint: "ws",
		DisableTLS: true, User: "test", Pass: "test",
	}
}

// A peer is controlled by the test. Reading a request, replying to it and
// closing a connection are explicit barriers, without timing the reconnect.
type wsPeer struct {
	t *testing.T
	*websocket.Conn
}

func (p wsPeer) read(method string) btcjson.Request {
	p.t.Helper()
	require.NoError(p.t, p.SetReadDeadline(time.Now().Add(4*time.Second)))
	var r btcjson.Request
	require.NoError(p.t, p.ReadJSON(&r))
	require.Equal(p.t, method, r.Method)
	return r
}

func (p wsPeer) reply(req btcjson.Request, result string) {
	p.t.Helper()
	require.NoError(p.t, p.WriteJSON(map[string]interface{}{
		"id": req.ID, "result": json.RawMessage(result),
	}))
}

func wsServer(t *testing.T) (*ConnConfig, func() wsPeer) {
	t.Helper()
	connections := make(chan *websocket.Conn, 8)
	stop := make(chan struct{})
	var handlers sync.WaitGroup
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer func() {
			if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				t.Errorf("close websocket peer: %v", err)
			}
		}()
		select {
		case connections <- conn:
			<-stop
		case <-stop:
		}
	}))
	t.Cleanup(func() {
		close(stop)
		server.Close()
		// httptest no longer owns connections after the upgrade.
		handlers.Wait()
	})
	return wsConfig(server), func() wsPeer {
		t.Helper()
		return wsPeer{t, awaitRPC(t, connections)}
	}
}

func wsClient(t *testing.T, autoReconnect bool, handlers *NotificationHandlers) (*Client, func() wsPeer) {
	t.Helper()
	cfg, accept := wsServer(t)
	cfg.DisableAutoReconnect = !autoReconnect
	client, err := New(cfg, handlers)
	require.NoError(t, err)
	t.Cleanup(func() {
		client.Shutdown()
		client.WaitForShutdown()
	})
	return client, accept
}

func TestConnectInterruptedHandshake(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
			conn, err := upgrader.Upgrade(w, r, nil)
			if err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer server.Close()
	defer close(release)
	cfg := wsConfig(server)
	cfg.DisableConnectOnNew = true
	cfg.DisableAutoReconnect = true
	client, err := New(cfg, nil)
	require.NoError(t, err)
	require.False(t, client.Disconnected())
	_, err = client.GetBlockCount()
	require.ErrorIs(t, err, ErrClientNotConnected)

	connected := make(chan error, 1)
	go func() { connected <- client.Connect(0) }()
	awaitRPC(t, started)
	require.ErrorIs(t, client.Connect(1), ErrClientAlreadyConnected)
	stopped := make(chan struct{})
	go func() {
		client.Shutdown()
		client.WaitForShutdown()
		close(stopped)
	}()
	awaitRPC(t, stopped)
	require.ErrorIs(t, awaitRPC(t, connected), ErrClientShutdown)
	require.ErrorIs(t, client.Connect(1), ErrClientShutdown)
	_, err = client.GetBlockCount()
	require.ErrorIs(t, err, ErrClientShutdown)
}

func TestConnectInterruptedProxy(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { require.NoError(t, listener.Close()) }()
	require.NoError(t, listener.(*net.TCPListener).SetDeadline(time.Now().Add(4*time.Second)))
	client, err := New(&ConnConfig{
		DisableConnectOnNew: true, DisableTLS: true,
		Host: "127.0.0.1:8334", Proxy: listener.Addr().String(),
		User: "test", Pass: "test",
	}, nil)
	require.NoError(t, err)
	defer client.Shutdown()
	done := make(chan error, 1)
	go func() { done <- client.Connect(1) }()
	// The proxy accepts the connection but never finishes negotiation.
	conn, err := listener.Accept()
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	client.Shutdown()
	require.ErrorIs(t, awaitRPC(t, done), ErrClientShutdown)
	client.WaitForShutdown()
}

func TestConnectCallbackAndVersionRefresh(t *testing.T) {
	cfg, accept := wsServer(t)
	cfg.DisableConnectOnNew = true
	var client *Client
	versions := make(chan BackendVersion, 2)
	handlers := &NotificationHandlers{OnClientConnected: func() {
		v, _ := client.BackendVersion()
		versions <- v
	}}
	var err error
	client, err = New(cfg, handlers)
	require.NoError(t, err)
	defer func() {
		client.Shutdown()
		client.WaitForShutdown()
	}()
	require.NoError(t, client.Connect(1))
	first := accept()
	first.reply(first.read("getinfo"), `{"version":230000}`)
	require.Equal(t, BtcdPre2401, awaitRPC(t, versions))
	client.Disconnect()
	next := accept()
	next.reply(next.read("getinfo"), `{"version":250000}`)
	require.Equal(t, BtcdPost2401, awaitRPC(t, versions))
	ping := client.RawRequestAsync("ping", nil)
	next.reply(next.read("ping"), "null")
	require.NoError(t, awaitRPC(t, ping).err)
}

func TestWebsocketDisconnectWithoutRetry(t *testing.T) {
	client, accept := wsClient(t, false, nil)
	peer := accept()
	require.ErrorIs(t, client.Connect(1), ErrClientAlreadyConnected)
	pending := client.GetBlockCountAsync()
	peer.read("getblockcount")
	client.Disconnect()
	require.ErrorIs(t, awaitRPC(t, pending).err, ErrClientDisconnect)
	client.WaitForShutdown()
	require.True(t, client.Disconnected())
	_, err := client.GetBlockCount()
	require.ErrorIs(t, err, ErrClientShutdown)
}

func TestReconnectVersionProbe(t *testing.T) {
	client, accept := wsClient(t, true, nil)
	peer := accept()
	version := make(chan BackendVersion, 1)
	go func() {
		v, _ := client.BackendVersion()
		version <- v
	}()
	first := peer.read("getinfo")
	require.NoError(t, peer.Close())
	next := accept()
	retry := next.read("getinfo")
	require.Equal(t, first.ID, retry.ID)
	next.reply(retry, `{"version":250000}`)
	require.Equal(t, BtcdPost2401, awaitRPC(t, version))
}

func TestReconnectRescan(t *testing.T) {
	client, accept := wsClient(t, true, nil)
	peer := accept()
	rescan := client.RawRequestAsync("rescan", nil)
	pending := client.GetBlockCountAsync()
	peer.read("rescan")
	req := peer.read("getblockcount")
	require.NoError(t, peer.Close())
	next := accept()
	retry := next.read("getblockcount")
	require.Equal(t, req.ID, retry.ID)
	next.reply(retry, "144")
	require.NoError(t, awaitRPC(t, pending).err)
	require.ErrorIs(t, awaitRPC(t, rescan).err, ErrClientDisconnect)
}

func TestReconnectRegistrationInterrupted(t *testing.T) {
	client, accept := wsClient(t, true, &NotificationHandlers{})
	peer := accept()
	blocks := client.NotifyBlocksAsync()
	peer.reply(peer.read("notifyblocks"), "null")
	require.NoError(t, awaitRPC(t, blocks).err)

	pending := client.GetBlockCountAsync()
	first := peer.read("getblockcount")
	require.NoError(t, peer.Close())
	middle := accept()
	middle.read("notifyblocks")
	// Drop the first restoration attempt before it can reply.
	require.NoError(t, middle.Close())
	next := accept()
	next.reply(next.read("notifyblocks"), "null")
	retry := next.read("getblockcount")
	require.Equal(t, first.ID, retry.ID)
	next.reply(retry, "144")
	require.NoError(t, awaitRPC(t, pending).err)
	check := client.RawRequestAsync("ping", nil)
	next.reply(next.read("ping"), "null")
	require.NoError(t, awaitRPC(t, check).err)
}

func TestReconnectNewRequestDuringRegistration(t *testing.T) {
	client, accept := wsClient(t, true, &NotificationHandlers{})
	peer := accept()
	blocks := client.NotifyBlocksAsync()
	peer.reply(peer.read("notifyblocks"), "null")
	require.NoError(t, awaitRPC(t, blocks).err)
	pending := client.GetBlockCountAsync()
	old := peer.read("getblockcount")
	require.NoError(t, peer.Close())
	next := accept()
	registration := next.read("notifyblocks")
	// This call belongs to the new socket and must only be sent once.
	newCall := client.RawRequestAsync("newcall", nil)
	next.reply(registration, "null")
	retry := next.read("getblockcount")
	require.Equal(t, old.ID, retry.ID)
	next.reply(retry, "145")
	next.reply(next.read("newcall"), "true")
	require.NoError(t, awaitRPC(t, pending).err)
	require.NoError(t, awaitRPC(t, newCall).err)
	ping := client.RawRequestAsync("ping", nil)
	next.reply(next.read("ping"), "null")
	require.NoError(t, awaitRPC(t, ping).err)
}

func TestReconnectRejectedRegistration(t *testing.T) {
	client, accept := wsClient(t, true, &NotificationHandlers{})
	peer := accept()
	blocks := client.NotifyBlocksAsync()
	peer.reply(peer.read("notifyblocks"), "null")
	require.NoError(t, awaitRPC(t, blocks).err)
	require.NoError(t, peer.Close())
	next := accept()
	req := next.read("notifyblocks")
	f := client.GetBlockCountAsync()
	require.NoError(t, next.WriteJSON(map[string]interface{}{
		"id": req.ID, "error": &btcjson.RPCError{Code: -1, Message: "unavailable"},
	}))
	// No command should be sent on the failed subscription connection.
	_, _, err := next.ReadMessage()
	require.Error(t, err)
	client.Shutdown()
	require.ErrorIs(t, awaitRPC(t, f).err, ErrClientShutdown)
	client.WaitForShutdown()
}

func TestReconnectNotificationState(t *testing.T) {
	client, accept := wsClient(t, true, &NotificationHandlers{})
	peer := accept()
	rejected := client.NotifyBlocksAsync()
	request := peer.read("notifyblocks")
	require.NoError(t, peer.WriteJSON(map[string]interface{}{
		"id": request.ID, "error": &btcjson.RPCError{Code: -1, Message: "unavailable"},
	}))
	require.Error(t, awaitRPC(t, rejected).err)
	for _, verbose := range []bool{true, false} {
		f := client.NotifyNewTransactionsAsync(verbose)
		peer.reply(peer.read("notifynewtransactions"), "null")
		require.NoError(t, awaitRPC(t, f).err)
	}
	require.NoError(t, peer.Close())
	next := accept()
	reg := next.read("notifynewtransactions")
	require.Len(t, reg.Params, 1)
	require.Equal(t, "false", string(reg.Params[0]))
	next.reply(reg, "null")
	stop := client.SendCmd(btcjson.NewStopNotifyNewTransactionsCmd())
	next.reply(next.read("stopnotifynewtransactions"), "null")
	require.NoError(t, awaitRPC(t, stop).err)
	require.NoError(t, next.Close())
	last := accept()
	pending := client.GetBlockCountAsync()
	last.reply(last.read("getblockcount"), "145")
	require.NoError(t, awaitRPC(t, pending).err)
}

func TestConnectNoDelayAfterLastFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	cfg := wsConfig(server)
	cfg.DisableConnectOnNew = true
	client, err := New(cfg, nil)
	require.NoError(t, err)
	defer client.Shutdown()
	require.Error(t, client.Connect(-1))
	done := make(chan error, 1)
	go func() { done <- client.Connect(1) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrInvalidAuth)
	case <-time.After(connectionRetryInterval / 2):
		t.Fatal("Connect waited for a retry that will never occur")
	}
}

func TestReconnectShutdownDuringBackoff(t *testing.T) {
	peer := make(chan *websocket.Conn, 1)
	retrying := make(chan struct{}, 1)
	var initial atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !initial.Swap(true) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			peer <- conn
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		retrying <- struct{}{}
	}))
	defer server.Close()
	client, err := New(wsConfig(server), nil)
	require.NoError(t, err)
	defer client.Shutdown()
	require.NoError(t, awaitRPC(t, peer).Close())
	awaitRPC(t, retrying)
	pending := client.GetBlockCountAsync()
	client.Shutdown()
	stopped := make(chan struct{})
	go func() {
		client.WaitForShutdown()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(connectionRetryInterval / 2):
		t.Fatal("shutdown waited for the retry interval")
	}
	require.ErrorIs(t, awaitRPC(t, pending).err, ErrClientShutdown)
}

func TestReconnectDuringReplay(t *testing.T) {
	// An unbuffered writer holds replay between commands. This models a
	// full socket queue without relying on the kernel's TCP buffer size.
	c, err := New(&ConnConfig{DisableConnectOnNew: true}, nil)
	require.NoError(t, err)
	ws := &wsConnection{out: make(chan *jsonRequest), done: make(chan struct{})}
	c.ws, c.connectedOnce = ws, true
	defer func() {
		close(ws.done)
		c.requestLock.Lock()
		c.ws = nil
		c.requestLock.Unlock()
		c.Shutdown()
		c.WaitForShutdown()
	}()
	first := c.RawRequestAsync("first", nil)
	second := c.RawRequestAsync("second", nil)
	third := c.RawRequestAsync("third", nil)
	replayed := make(chan struct{})
	go func() {
		c.resendRequests(ws)
		close(replayed)
	}()
	read := func(want string) {
		t.Helper()
		var request btcjson.Request
		require.NoError(t, json.Unmarshal(awaitRPC(t, ws.out).marshalledJSON, &request))
		require.Equal(t, want, request.Method)
	}
	read("first")
	// The outstanding replay already includes the second and third
	// commands. A new request must queue behind them without competing
	// with the replay sender for the next available write.
	rec, err := c.newRequest(btcjson.NewGetBlockCountCmd(), false)
	require.NoError(t, err)
	direct, err := c.addRequest(rec)
	require.NoError(t, err)
	require.Nil(t, direct, "a late request could overtake the replay")
	read("second")
	read("third")
	read("getblockcount")
	awaitRPC(t, replayed)
	for _, pending := range []chan *Response{first, second, third, rec.responseChan} {
		require.Empty(t, pending)
	}
}

func TestReconnectBurst(t *testing.T) {
	client, accept := wsClient(t, true, &NotificationHandlers{})
	peer := accept()
	blocks := client.NotifyBlocksAsync()
	peer.reply(peer.read("notifyblocks"), "null")
	require.NoError(t, awaitRPC(t, blocks).err)

	// Both the old requests and those issued during restoration exceed
	// one socket's write buffer.
	const size = 2*sendBufferSize + 1
	futures := make([]FutureRawResult, 2*size)
	send := func(i int) {
		futures[i] = client.RawRequestAsync("echo", []json.RawMessage{
			json.RawMessage(strconv.Itoa(i)),
		})
	}
	for i := 0; i < size; i++ {
		send(i)
		peer.read("echo")
	}
	require.NoError(t, peer.Close())
	next := accept()
	reg := next.read("notifyblocks")
	for i := size; i < len(futures); i++ {
		send(i)
	}
	next.reply(reg, "null")
	for i := range futures {
		req := next.read("echo")
		require.Len(t, req.Params, 1)
		require.Equal(t, strconv.Itoa(i), string(req.Params[0]))
		next.reply(req, strconv.Itoa(i))
	}
	for i, future := range futures {
		res := awaitRPC(t, future)
		require.NoError(t, res.err)
		require.Equal(t, strconv.Itoa(i), string(res.result))
	}
	last := client.GetBlockCountAsync()
	next.reply(next.read("getblockcount"), "145")
	require.NoError(t, awaitRPC(t, last).err)
}

func TestReconnectFilterAndStops(t *testing.T) {
	client, accept := wsClient(t, true, &NotificationHandlers{})
	peer := accept()
	op := btcjson.OutPoint{Hash: strings.Repeat("a", 64), Index: 3}
	call := func(method string, cmd interface{}) {
		t.Helper()
		f := client.SendCmd(cmd)
		peer.reply(peer.read(method), "null")
		require.NoError(t, awaitRPC(t, f).err)
	}
	call("loadtxfilter", btcjson.NewLoadTxFilterCmd(true, []string{"old"}, nil))
	call("loadtxfilter", btcjson.NewLoadTxFilterCmd(true, []string{"current"}, nil))
	call("loadtxfilter", btcjson.NewLoadTxFilterCmd(false, []string{"current"}, []btcjson.OutPoint{op}))
	call("notifyblocks", btcjson.NewNotifyBlocksCmd())
	call("stopnotifyblocks", btcjson.NewStopNotifyBlocksCmd())
	call("notifyreceived", btcjson.NewNotifyReceivedCmd([]string{"old", "watch"}))
	call("stopnotifyreceived", btcjson.NewStopNotifyReceivedCmd([]string{"old"}))
	call("notifyspent", btcjson.NewNotifySpentCmd([]btcjson.OutPoint{op}))
	call("stopnotifyspent", btcjson.NewStopNotifySpentCmd([]btcjson.OutPoint{op}))
	require.NoError(t, peer.Close())
	next := accept()
	filter := next.read("loadtxfilter")
	want, err := json.Marshal([]interface{}{true, []string{"current"}, []btcjson.OutPoint{op}})
	require.NoError(t, err)
	got, err := json.Marshal(filter.Params)
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(got))
	next.reply(filter, "null")
	received := next.read("notifyreceived")
	require.Len(t, received.Params, 1)
	require.JSONEq(t, `["watch"]`, string(received.Params[0]))
	next.reply(received, "null")
	f := client.GetBlockCountAsync()
	next.reply(next.read("getblockcount"), "145")
	require.NoError(t, awaitRPC(t, f).err)
}

func TestWebsocketResponseIDs(t *testing.T) {
	client, accept := wsClient(t, false, nil)
	peer := accept()
	const highID = uint64(1<<53 + 1)
	atomic.StoreUint64(&client.id, highID-1)
	f := client.GetBlockCountAsync()
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(4*time.Second)))
	var req struct{ ID uint64 }
	require.NoError(t, peer.ReadJSON(&req))
	require.Equal(t, highID, req.ID)
	require.NoError(t, peer.WriteJSON(map[string]interface{}{"id": req.ID, "result": 145}))
	require.Equal(t, "145", string(awaitRPC(t, f).result))

	missing := client.RawRequestAsync("ping", nil)
	require.NoError(t, peer.ReadJSON(&req))
	require.NoError(t, peer.WriteJSON(map[string]interface{}{"id": req.ID}))
	require.ErrorContains(t, awaitRPC(t, missing).err, "missing websocket RPC result")
}

func TestReconnectUsesSentParameters(t *testing.T) {
	client, accept := wsClient(t, true, &NotificationHandlers{})
	peer := accept()
	call := func(method string, cmd any, reuse func()) btcjson.Request {
		t.Helper()
		f := client.SendCmd(cmd)
		req := peer.read(method)
		// The caller can reuse the command as soon as SendCmd returns.
		reuse()
		peer.reply(req, "null")
		require.NoError(t, awaitRPC(t, f).err)
		return req
	}

	op := btcjson.OutPoint{Hash: strings.Repeat("a", 64), Index: 3}
	addresses := []string{"original"}
	points := []btcjson.OutPoint{op}
	filter := btcjson.NewLoadTxFilterCmd(true, addresses, points)
	sentFilter := call("loadtxfilter", filter, func() {
		addresses[0] = "changed"
		points[0].Index++
		filter.Reload = false
	})
	verbose := true
	sentVerbose := call("notifynewtransactions", btcjson.NewNotifyNewTransactionsCmd(&verbose),
		func() { verbose = false })
	points[0] = op
	sentSpent := call("notifyspent", btcjson.NewNotifySpentCmd(points),
		func() { points[0].Index++ })
	addresses[0] = "original"
	sentReceived := call("notifyreceived", btcjson.NewNotifyReceivedCmd(addresses),
		func() { addresses[0] = "changed" })

	// Interrupt each registration in turn. Every new connection must
	// restore the complete original snapshot before replaying the read,
	// including the registrations acknowledged on the previous socket.
	pending := client.GetBlockCountAsync()
	read := peer.read("getblockcount")
	sent := []btcjson.Request{sentFilter, sentVerbose, sentSpent, sentReceived}
	for stop := 0; stop <= len(sent); stop++ {
		require.NoError(t, peer.Close())
		peer = accept()
		for i, original := range sent {
			restored := peer.read(original.Method)
			require.Equal(t, original.Params, restored.Params, original.Method)
			if i == stop {
				break
			}
			peer.reply(restored, "null")
		}
	}
	replayed := peer.read(read.Method)
	require.Equal(t, read.ID, replayed.ID)
	peer.reply(replayed, "145")
	require.NoError(t, awaitRPC(t, pending).err)
}

func TestWebsocketMalformedReply(t *testing.T) {
	client, accept := wsClient(t, true, &NotificationHandlers{})
	peer := accept()
	// A failed integer decode can allocate a pointer to zero. Only a
	// correctly decoded ID may complete the outstanding request for zero.
	atomic.StoreUint64(&client.id, ^uint64(0))
	count := client.GetBlockCountAsync()
	first := peer.read("getblockcount")
	require.EqualValues(t, 0, first.ID)
	require.NoError(t, peer.WriteJSON(map[string]any{"id": 0.5, "result": 999}))

	registered := client.NotifyBlocksAsync()
	second := peer.read("notifyblocks")
	require.NoError(t, peer.WriteJSON(map[string]any{"id": second.ID, "error": "unstructured"}))
	// The valid reply is a barrier for the two frames above.
	peer.reply(first, "145")
	reply := awaitRPC(t, count)
	require.NoError(t, reply.err)
	require.Equal(t, "145", string(reply.result))
	select {
	case response := <-registered:
		var typeErr *json.UnmarshalTypeError
		require.ErrorAs(t, response.err, &typeErr)
	default:
		t.Fatal("valid response ID left a request pending after a decode error")
	}

	require.NoError(t, peer.Close())
	next := accept()
	// A malformed acknowledgment must neither register a subscription
	// nor cause the command to be replayed as a pending request.
	f := client.GetBlockCountAsync()
	next.reply(next.read("getblockcount"), "146")
	require.Equal(t, "146", string(awaitRPC(t, f).result))
}

func TestClientHandlerOwnership(t *testing.T) {
	cfg, accept := wsServer(t)
	cfg.DisableConnectOnNew = true
	events := make(chan string, 8)
	var handlers NotificationHandlers
	newClient := func(name string) *Client {
		t.Helper()
		handlers.OnClientConnected = func() { events <- name + " connected" }
		handlers.OnUnknownNotification = func(method string, _ []json.RawMessage) {
			events <- name + " " + method
		}
		client, err := New(cfg, &handlers)
		require.NoError(t, err)
		t.Cleanup(func() {
			client.Shutdown()
			client.WaitForShutdown()
		})
		return client
	}

	// Reuse a single registration struct while building two clients,
	// then connect them only after the second struct assignment.
	first, second := newClient("first"), newClient("second")
	check := func(client *Client, name string) {
		t.Helper()
		require.NoError(t, client.Connect(1))
		peer := accept()
		require.Equal(t, name+" connected", awaitRPC(t, events))
		require.NoError(t, peer.WriteJSON(map[string]any{
			"id": nil, "method": "event", "params": []any{},
		}))
		require.Equal(t, name+" event", awaitRPC(t, events))
	}
	check(first, "first")
	check(second, "second")
}
