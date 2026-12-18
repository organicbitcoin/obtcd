// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

func TestStatusRPCEnvelopes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		body    string
		wantErr bool
	}{
		{"response", 200, `{"result":42,"error":null,"id":1}`, false},
		{"zero", 200, `{"result":0,"error":null,"id":1}`, false},
		{"missing id", 200, `{"result":42,"error":null}`, true},
		{"null id", 200, `{"result":42,"error":null,"id":null}`, true},
		{"mismatched id", 200, `{"result":42,"error":null,"id":2}`, true},
		{"string id", 200, `{"result":42,"error":null,"id":"1"}`, true},
		{"array id", 200, `{"result":42,"error":null,"id":[1]}`, true},
		{"null result", 200, `{"result":null,"error":null,"id":1}`, true},
		{"missing result", 200, `{"error":null,"id":1}`, true},
		{"wrong type", 200, `{"result":"42","error":null,"id":1}`, true},
		{"malformed", 200, `{"id":1`, true},
		{"RPC failure", 200, `{"result":null,"error":{"code":-8,"message":"invalid"},"id":1}`, true},
		{"no body", 503, "", true},
		{"error body", 500, "node stopped", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ID     int
					Method string
					Params []string
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.Method != "POST" || req.Method != "getblockcount" || req.ID != 1 || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("wrong RPC request: %v", err)
				}
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			caller, err := newJSONRPCCaller(&config{RPCServer: strings.TrimPrefix(srv.URL, "http://"), NoTLS: true, RPCTimeout: time.Second})
			require.NoError(t, err)
			defer caller.httpClient.CloseIdleConnections()
			result := -1
			err = caller.Call(context.Background(), "getblockcount", nil, &result)
			if !tc.wantErr {
				require.NoError(t, err)
				if tc.name == "zero" {
					require.Zero(t, result)
				} else {
					require.Equal(t, 42, result)
				}
				return
			}
			require.Error(t, err)
			require.Equal(t, -1, result)
			if tc.name == "RPC failure" {
				var failure *btcjson.RPCError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, btcjson.RPCErrorCode(-8), failure.Code)
			}
		})
	}
}

func TestStatusRPCTransport(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"result":42,"error":null,"id":1}`)
	}))
	defer srv.Close()
	cfg := &config{RPCServer: strings.TrimPrefix(srv.URL, "https://"), RPCCert: filepath.Join(t.TempDir(), "test.cert"), RPCTimeout: 2 * time.Second}
	_, err := newJSONRPCCaller(cfg)
	require.Error(t, err)
	require.NoError(t, os.WriteFile(cfg.RPCCert, []byte("bad cert"), 0600))
	_, err = newJSONRPCCaller(cfg)
	require.Error(t, err)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	require.NoError(t, os.WriteFile(cfg.RPCCert, cert, 0600))
	caller, err := newJSONRPCCaller(cfg)
	require.NoError(t, err)
	defer caller.httpClient.CloseIdleConnections()
	count := 0
	require.NoError(t, caller.Call(context.Background(), "getblockcount", nil, &count))
	require.Equal(t, 42, count)
	require.NoError(t, caller.Call(context.Background(), "getblockcount", nil, nil))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, caller.Call(ctx, "getblockcount", nil, &count), context.Canceled)
	require.Error(t, caller.Call(context.Background(), "getblockcount", []any{make(chan int)}, &count))
}
