// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestConfiguredNetworkMatchesRPCBeforeSnapshot(t *testing.T) {
	f := statusFixture(strings.Repeat("a", 64))
	var calls atomic.Int32
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			ID     json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
			http.Error(w, "bad request", 400)
			return
		}
		calls.Add(1)
		writeFakeRPCResponse(t, w, req.ID, f.results[req.Method])
	}))
	defer rpc.Close()
	host := strings.TrimPrefix(rpc.URL, "http://")
	for _, name := range []string{"obtcregtest", "obtctestnet"} {
		want := http.StatusOK
		match := name == "obtcregtest"
		if !match {
			want = http.StatusServiceUnavailable
		}
		cfg := &config{NetworkName: name, NoTLS: true, RPCTimeout: time.Second}
		calls.Store(0)
		var stdout, stderr bytes.Buffer
		code := runStatus([]string{"--notls", "--" + name, "--rpcserver=" + host, "--listen=127.0.0.1:0"}, &stdout, &stderr,
			func(_ string, h http.Handler) error {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
				if w.Code != want {
					t.Errorf("%s: health status %d, want %d", name, w.Code, want)
				}
				return nil
			})
		if code != 0 {
			t.Errorf("status command failed %s", stderr.String())
		}
		source := rpcNodeSnapshotSource{cfg: cfg}
		report, err := source.Snapshot(context.Background(), devnetNode{RPCServer: host})
		if (err == nil) != match || (report != nil) != match {
			t.Errorf("devnet %s snapshot=%t err=%v", name, report != nil, err)
		}
		lab := &testnetLabServer{cfg: cfg, timeout: time.Second}
		node := labNode{RPCServer: host}
		if snap := lab.collectNode(context.Background(), node); snap.Healthy != match {
			t.Errorf("lab %s status=%t err=%s", name, snap.Healthy, snap.Error)
		}
		detail, err := lab.loadLabCommitmentDetail(context.Background(), node)
		if (err == nil) != match || (detail != nil) != match {
			t.Errorf("lab %s commitment=%t err=%v", name, detail != nil, err)
		}
		if !match && calls.Load() != 4 {
			t.Errorf("continued reading wrong chain after first call: %d calls", calls.Load())
		}
	}
}
