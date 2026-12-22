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
	conn   net.Conn
	output io.Writer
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
	return &rpcPipeWriter{httptest.NewRecorder(), c, &bytes.Buffer{}},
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
