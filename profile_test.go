// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProfileServerLifecycle(t *testing.T) {
	client := &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	req, err := http.NewRequest(http.MethodGet, "http://localhost/", nil)
	require.NoError(t, err)
	_, original := http.DefaultServeMux.Handler(req)
	for i := range 4 {
		listener := startupListener(t)
		addr := listener.Addr().String()
		stop := serveProfile(listener)
		t.Cleanup(func() { require.NoError(t, stop()) })
		if i%2 == 0 {
			for _, path := range []string{"/", "/debug/pprof/"} {
				resp, err := client.Get("http://" + addr + path)
				require.NoError(t, err)
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, resp.Body.Close())
				require.NoError(t, err)
				if path == "/" {
					require.Equal(t, http.StatusSeeOther, resp.StatusCode)
					require.Equal(t, "/debug/pprof", resp.Header.Get("Location"))
				} else {
					require.Equal(t, http.StatusOK, resp.StatusCode)
					require.Contains(t, string(body), "goroutine")
				}
			}
		}
		// Also exercise shutdown immediately after launching Serve.
		require.NoError(t, stop())
		checkReleased(t, addr)
		_, pattern := http.DefaultServeMux.Handler(req)
		require.Equal(t, original, pattern)
	}
}
