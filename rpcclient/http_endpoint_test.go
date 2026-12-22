// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHTTPRPCEndpoints(t *testing.T) {
	for _, test := range []struct {
		host string
		tls  bool
		want string
	}{
		{"8332", false, "http://localhost:8332"},
		{":8332/wallet/example", false, "http://localhost:8332/wallet/example"},
		{"127.0.0.1:8332/wallet/one%2Ftwo", false, "http://127.0.0.1:8332/wallet/one%2Ftwo"},
		{"localhost", true, "https://localhost"},
		{"::1", false, "http://[::1]"},
		{"[::1]:8332", false, "http://[::1]:8332"},
		{"[fe80::1%25lo0]:8332", true, "https://[fe80::1%25lo0]:8332"},
		{"unix:///tmp/node.sock", false, "http://unix"},
	} {
		cfg := &ConnConfig{Host: test.host, DisableTLS: !test.tls}
		url, err := cfg.httpURL()
		require.NoError(t, err, test.host)
		require.Equal(t, test.want, url)
	}
	for _, host := range []string{"", "/path", "http://localhost:1234", "localhost:65536", "127.0.0.1:not-a-port", "unix://", "[::1"} {
		cfg := &ConnConfig{Host: host, HTTPPostMode: true}
		client, err := New(cfg, nil)
		if client != nil {
			client.Shutdown()
			client.WaitForShutdown()
		}
		require.Error(t, err, host)
	}
}

func checkHTTPHeight(t *testing.T, host string) {
	t.Helper()
	client, err := New(&ConnConfig{Host: host, HTTPPostMode: true, DisableTLS: true, User: "test", Pass: "test"}, nil)
	require.NoError(t, err)
	defer func() { client.Shutdown(); client.WaitForShutdown() }()
	height, err := client.GetBlockCount()
	require.NoError(t, err)
	require.EqualValues(t, 42, height)
}

func TestHTTPWalletPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/wallet/alpha%2Fbeta" || r.URL.Query().Get("node") != "2" {
			t.Errorf("wrong endpoint %v", r.URL)
		}
		_, _ = io.WriteString(w, `{"id":1,"result":42}`)
	}))
	defer srv.Close()
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	checkHTTPHeight(t, strings.TrimPrefix(srv.URL, "http://")+"/wallet/alpha%2Fbeta?node=2")
	checkHTTPHeight(t, port+"/wallet/alpha%2Fbeta?node=2")
}

func TestHTTPUnixSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix domain socket")
	}
	path := filepath.Join(t.TempDir(), "rpc.sock")
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "unix" {
			t.Errorf("unexpected host %s", r.Host)
		}
		_, _ = io.WriteString(w, `{"id":1,"result":42}`)
	})}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ln) }()
	t.Cleanup(func() {
		require.NoError(t, server.Close())
		require.ErrorIs(t, awaitRPC(t, done), http.ErrServerClosed)
	})
	checkHTTPHeight(t, "unix://"+path)
}
