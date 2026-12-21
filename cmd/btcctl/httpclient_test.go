// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

// rpcFixture records the exact request so the caller can check CLI arguments
// after the HTTP handler exits. Only the local test server is contacted.
func rpcFixture(t *testing.T, status int, reply string) (*config, <-chan string) {
	t.Helper()
	requests := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected RPC request method or content type")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading request: %v", err)
		}
		select {
		case requests <- string(body):
		default:
			t.Error("unexpected extra request")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(server.Close)
	return &config{
		RPCServer: strings.TrimPrefix(server.URL, "http://"),
		NoTLS:     true,
	}, requests
}

func TestSendPostRequest(t *testing.T) {
	request, err := btcjson.MarshalCmd(btcjson.RpcVersion1, 1, btcjson.NewGetBlockCountCmd())
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		status int
		reply  string
		want   string
		fail   string
	}{
		{"number", 200, `{"id":1,"result":9007199254740993,"error":null}`, "9007199254740993", ""},
		{"null result", 200, `{"id":1,"result":null,"error":null}`, "null", ""},
		{"rpc error", 200, `{"id":null,"error":{"code":-8,"message":"invalid height"}}`, "", "invalid height"},
		{"no result", 200, `{"id":1,"error":null}`, "", "missing result"},
		{"null reply", 200, `null`, "", "missing result"},
		{"missing id", 200, `{"result":42}`, "", "response id"},
		{"wrong id", 200, `{"id":2,"result":42}`, "", "response id"},
		{"invalid JSON", 200, `{"id":1`, "", "unexpected end"},
		{"http status", 503, "", "", "503 Service Unavailable"},
		{"http message", 500, "server busy", "", "server busy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, requests := rpcFixture(t, tc.status, tc.reply)
			got, err := sendPostRequest(request, cfg)
			require.Len(t, requests, 1)
			require.JSONEq(t, string(request), <-requests)
			if tc.fail == "" {
				require.NoError(t, err)
				require.Equal(t, tc.want, string(got))
				return
			}
			require.ErrorContains(t, err, tc.fail)
			require.Empty(t, got)
			if tc.name == "rpc error" {
				var rpcErr *btcjson.RPCError
				require.ErrorAs(t, err, &rpcErr)
				require.EqualValues(t, -8, rpcErr.Code)
			}
		})
	}
}

func TestPostInvalidServer(t *testing.T) {
	_, err := sendPostRequest([]byte("{}"), &config{RPCServer: "[::1", NoTLS: true})
	require.Error(t, err)
}

func TestRPCURL(t *testing.T) {
	for _, tc := range []struct{ server, want string }{
		{"localhost:9528", "https://localhost:9528"},
		{"localhost:9528/wallet/test", "https://localhost:9528/wallet/test"},
		{"[::1]:29528", "https://[::1]:29528"},
		{"[fe80::1%en0]:29528", "https://[fe80::1%25en0]:29528"},
		{"[fe80::1%en0]:29528/rpc", "https://[fe80::1%25en0]:29528/rpc"},
	} {
		cfg := config{RPCServer: tc.server}
		require.Equal(t, tc.want, cfg.rpcURL())
		req, err := http.NewRequest(http.MethodPost, cfg.rpcURL(), nil)
		require.NoError(t, err)
		require.Equal(t, tc.server, req.URL.Host+req.URL.Path)
	}
}

func TestPostLocalTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"id":1,"result":145}`)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "rpc.cert")
	cfg := &config{RPCServer: strings.TrimPrefix(server.URL, "https://"), RPCCert: path}
	req := []byte(`{"jsonrpc":"1.0","id":1,"method":"getblockcount","params":[]}`)
	_, err := sendPostRequest(req, cfg)
	require.ErrorIs(t, err, os.ErrNotExist)

	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	require.NoError(t, os.WriteFile(path, cert, 0600))
	got, err := sendPostRequest(req, cfg)
	require.NoError(t, err)
	require.Equal(t, "145", string(got))
}
