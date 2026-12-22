// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/websocket"
	"github.com/stretchr/testify/require"
)

type blockedCountQuery struct {
	rpcserverConnManager
	entered chan struct{}
	release chan struct{}
}

func (q *blockedCountQuery) ConnectedCount() int32 {
	close(q.entered)
	<-q.release
	return 2
}

// Fail the deadline reset after the HTTP upgrade.
type wsDeadlineWriter struct{ http.ResponseWriter }

func (w wsDeadlineWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := w.ResponseWriter.(http.Hijacker).Hijack()
	if err != nil {
		return nil, nil, err
	}
	return badRPCDeadline{conn}, rw, nil
}

func openHandoffWebsocket(t *testing.T, s *rpcServer, failDeadline bool) *websocket.Conn {
	t.Helper()
	finished := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		if failDeadline {
			w = wsDeadlineWriter{w}
		}
		conn, err := websocket.Upgrade(w, r, nil, 0, 0)
		if err != nil {
			t.Error(err)
			return
		}
		s.WebsocketHandler(conn, r.RemoteAddr, true, true)
	}))
	t.Cleanup(server.Close)
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = conn.Close()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Error("websocket handler did not exit")
		}
	})
	return conn
}

func websocketQueryRPC(t *testing.T) (*rpcServer, *blockedCountQuery) {
	t.Helper()
	prev := cfg
	t.Cleanup(func() { cfg = prev })
	cfg = &config{RPCMaxWebsockets: 1, RPCMaxConcurrentReqs: 1}
	s, l := newLifecycleRPC(t)
	l.err = nil
	query := &blockedCountQuery{entered: make(chan struct{}), release: make(chan struct{})}
	s.cfg.ConnMgr = query
	s.ntfnMgr.Start()
	return s, query
}

const wsCountRequest = `{"jsonrpc":"2.0","id":1,"method":"getconnectioncount","params":[]}`

func TestWebsocketShutdownActiveRPC(t *testing.T) {
	for _, batch := range []bool{false, true} {
		payload, name := wsCountRequest, "single"
		if batch {
			payload, name = "["+payload+"]", "batch"
		}
		t.Run(name, func(t *testing.T) {
			s, query := websocketQueryRPC(t)
			release := sync.OnceFunc(func() { close(query.release) })
			defer release()
			conn := openHandoffWebsocket(t, s, false)
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(payload)))
			select {
			case <-query.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("RPC handler did not enter query")
			}
			stopped := make(chan error, 1)
			go func() { stopped <- s.Stop() }()
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			_, _, err := conn.ReadMessage()
			require.Error(t, err)
			var timeout net.Error
			if errors.As(err, &timeout) {
				require.False(t, timeout.Timeout())
			}
			select {
			case <-stopped:
				t.Fatal("Stop returned with an active websocket query")
			case <-time.After(30 * time.Millisecond):
			}
			release()
			select {
			case err := <-stopped:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("RPC shutdown did not finish")
			}
		})
	}
}

func TestWebsocketFailedHandoff(t *testing.T) {
	for _, mode := range []string{"deadline", "already stopped"} {
		t.Run(mode, func(t *testing.T) {
			s, query := websocketQueryRPC(t)
			close(query.release)
			if mode == "already stopped" {
				require.NoError(t, s.Stop())
			}
			conn := openHandoffWebsocket(t, s, mode == "deadline")
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			if err := conn.WriteMessage(websocket.TextMessage, []byte(wsCountRequest)); err == nil {
				_, _, err = conn.ReadMessage()
				require.Error(t, err)
				var timeout net.Error
				if errors.As(err, &timeout) {
					require.False(t, timeout.Timeout())
				}
			}
			select {
			case <-query.entered:
				t.Fatal("query dispatched after failed handoff")
			default:
			}
		})
	}
}
