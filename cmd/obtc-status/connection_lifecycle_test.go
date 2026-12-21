// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Every invocation creates a distinct transport. An idle connection on
// it cannot be reused by the next dashboard refresh.
func TestOneShotStatusClientsReleaseIdleConnections(t *testing.T) {
	var opened atomic.Int32
	closed := make(chan struct{}, 32)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"result":null,"error":{"code":-1,"message":"offline"},"id":1}`)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			opened.Add(1)
		case http.StateClosed:
			closed <- struct{}{}
		}
	}
	server.Start()
	defer server.Close()
	endpoint := strings.TrimPrefix(server.URL, "http://")
	cfg := &config{NoTLS: true, ObtcRegTest: true, NetworkName: "obtcregtest", RPCTimeout: time.Second}
	ctx := context.Background()
	dev := devnetNode{RPCServer: endpoint}
	source := rpcNodeSnapshotSource{cfg: cfg}
	fetcher := rpcDevnetBlockFetcher{cfg: cfg}
	lab := &testnetLabServer{cfg: cfg, timeout: time.Second}
	node := labNode{RPCServer: endpoint}
	if _, err := source.Snapshot(ctx, dev); err == nil {
		t.Error("expected unavailable status")
	}
	if _, err := fetcher.FetchBlock(ctx, dev, "0", "", devnetBlockViewModeRaw); err == nil {
		t.Error("expected unavailable block")
	}
	if _, err := fetcher.FetchRecentBlocks(ctx, dev, 1, devnetBlockViewModeRPC); err == nil {
		t.Error("expected unavailable history")
	}
	if got := lab.collectNode(ctx, node); got.Healthy {
		t.Error("unexpected healthy node")
	}
	if got := lab.collectWallet(ctx, labWallet{RPCServer: endpoint}); got.Healthy {
		t.Error("unexpected healthy wallet")
	}
	if _, err := lab.loadLabExpiryIndexDetail(ctx, node, "", "", ""); err == nil {
		t.Error("expected unavailable index")
	}
	if _, err := lab.loadLabReapDetail(ctx, node, 1); err == nil {
		t.Error("expected unavailable REAP")
	}
	if _, err := lab.loadLabCommitmentDetail(ctx, node); err == nil {
		t.Error("expected unavailable commitment")
	}
	const want = 8
	if n := opened.Load(); n != want {
		t.Fatalf("expected %d independent clients, got %d", want, n)
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for i := range want {
		select {
		case <-closed:
		case <-timer.C:
			t.Fatalf("%d of %d clients released their connection before server shutdown", i, want)
		}
	}
}
