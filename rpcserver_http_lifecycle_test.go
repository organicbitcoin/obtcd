// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// rpcPipeWriter models the handoff from net/http to the JSON handler.
// The request has already been read, the two endpoints never leave memory.
type rpcPipeWriter struct {
	*httptest.ResponseRecorder
	conn, remote net.Conn
	output       io.Writer
}

func (w *rpcPipeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.output)), nil
}

type badRPCDeadline struct{ net.Conn }

func (c badRPCDeadline) SetReadDeadline(time.Time) error {
	return errors.New("cannot clear read deadline")
}

func rpcPipeRequest(t *testing.T, body string) (*rpcPipeWriter, *http.Request, *rpcIdleConn) {
	t.Helper()
	local, remote := net.Pipe()
	t.Cleanup(func() { _ = remote.Close(); _ = local.Close() })
	c := &rpcIdleConn{Conn: local, reading: make(chan struct{}), closed: make(chan struct{})}
	return &rpcPipeWriter{ResponseRecorder: httptest.NewRecorder(), conn: c, remote: remote, output: &bytes.Buffer{}},
		httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), c
}

func TestRPCDeadlineFailure(t *testing.T) {
	s := &rpcServer{statusLines: make(map[int]string), requestProcessShutdown: make(chan struct{}, 1), quit: make(chan int)}
	w, r, c := rpcPipeRequest(t, `{"jsonrpc":"2.0","method":"stop","params":[],"id":1}`)
	w.conn = badRPCDeadline{c}
	s.jsonRPCRead(w, r, true)
	select {
	case <-c.closed:
	default:
		t.Fatal("connection not closed on deadline failure")
	}
	require.Empty(t, s.requestProcessShutdown, "request dispatched after transport setup failed")
	require.Empty(t, w.output.(*bytes.Buffer).Bytes())
}

type failingRPCBody struct {
	io.Reader
	closed bool
}

func (b *failingRPCBody) Close() error {
	b.closed = true
	return errors.New("incomplete body")
}

func TestRPCBodyErrorBeforeHandoff(t *testing.T) {
	s := &rpcServer{statusLines: make(map[int]string), requestProcessShutdown: make(chan struct{}, 1), quit: make(chan int)}
	w, r, c := rpcPipeRequest(t, `{"jsonrpc":"2.0","method":"stop","params":[],"id":1}`)
	b := &failingRPCBody{Reader: r.Body}
	r.Body = b
	s.jsonRPCRead(w, r, true)
	require.True(t, b.closed)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Empty(t, s.requestProcessShutdown)
	select {
	case <-c.closed:
		t.Fatal("handler took ownership after request body failed")
	default:
	}
}

type blockedRPCReply struct {
	*rpcIdleConn
	writing  chan struct{}
	deadline chan time.Time
	mode     string
}

func (c *blockedRPCReply) Write(p []byte) (int, error) {
	close(c.writing)
	return c.Conn.Write(p)
}

func (c *blockedRPCReply) SetWriteDeadline(d time.Time) error {
	c.deadline <- d
	switch c.mode {
	case "expired":
		// Expire immediately for repeated concurrent stop tests.
		return c.Conn.SetWriteDeadline(time.Now())
	case "deadline error":
		return errors.New("cannot update write deadline")
	}
	return c.Conn.SetWriteDeadline(d)
}

func TestRPCShutdownBlockedReply(t *testing.T) {
	checkBlockedRPCReply(t, "expired")
}

func TestRPCShutdownWriteGrace(t *testing.T) {
	for _, mode := range []string{"drain", "deadline error", "timeout"} {
		t.Run(mode, func(t *testing.T) { checkBlockedRPCReply(t, mode) })
	}
}

func checkBlockedRPCReply(t *testing.T, mode string) {
	t.Helper()
	s, l := newLifecycleRPC(t)
	l.err = nil
	s.statusLines = make(map[int]string)
	s.requestProcessShutdown = make(chan struct{}, 1)
	w, r, local := rpcPipeRequest(t, `{"jsonrpc":"2.0","method":"stop","params":[],"id":1}`)
	c := &blockedRPCReply{
		rpcIdleConn: local, writing: make(chan struct{}),
		deadline: make(chan time.Time, 1), mode: mode,
	}
	w.conn, w.output = c, c
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.jsonRPCRead(w, r, true)
	}()
	defer func() { _ = c.Close(); <-done }()
	select {
	case <-c.writing:
	case <-time.After(5 * time.Second):
		t.Fatal("RPC handler did not start writing")
	}
	require.Len(t, s.requestProcessShutdown, 1)
	began := time.Now()
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop() }()
	select {
	case d := <-c.deadline:
		require.False(t, d.Before(began.Add(rpcShutdownWriteTimeout)))
		require.False(t, d.After(time.Now().Add(rpcShutdownWriteTimeout)))
	case <-time.After(5 * time.Second):
		t.Fatal("no deadline for the final write")
	}
	if mode == "drain" {
		require.NoError(t, w.remote.SetReadDeadline(time.Now().Add(5*time.Second)))
		reply, err := io.ReadAll(w.remote)
		require.NoError(t, err)
		require.Contains(t, string(reply), "HTTP/1.1 200 OK")
		require.Contains(t, string(reply), `"result":"btcd stopping."`)
	}
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown blocked on a response")
	}
	if mode == "timeout" {
		require.GreaterOrEqual(t, time.Since(began), rpcShutdownWriteTimeout)
	}
	select {
	case <-c.closed:
	default:
		t.Fatal("RPC returned from Stop with a hijacked writer still blocked")
	}
}

func TestShutdownRPCWaitingForSync(t *testing.T) {
	db := startupDB(t)
	cfg.DisableListen = true
	s, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
	require.NoError(t, err)
	s.Start()
	defer func() { require.NoError(t, s.Stop()) }()
	resume := s.syncManager.Pause()
	defer close(resume)

	// A request admitted before shutdown can be waiting on the sync
	// queue. It must see the shutdown result before the final RPC wait.
	rpc := s.rpcServer
	require.True(t, rpc.beginRequest())
	finish := make(chan struct{})
	defer close(finish)
	current := make(chan bool, 1)
	go func() {
		defer rpc.requests.Done()
		<-rpc.quit
		current <- s.syncManager.IsCurrent()
		<-finish
	}()
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop() }()
	select {
	case ok := <-current:
		require.False(t, ok)
	case <-time.After(5 * time.Second):
		t.Fatal("RPC request still waiting for paused sync manager")
	}
	if rpc.beginRequest() {
		rpc.requests.Done()
		t.Fatal("new request admitted during shutdown")
	}
	select {
	case <-stopped:
		t.Fatal("shutdown returned with an RPC request still running")
	default:
	}
	finish <- struct{}{}
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("node did not exit after RPC finished")
	}
}
