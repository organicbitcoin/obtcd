// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDashboardCLI(t *testing.T) {
	dir := t.TempDir()
	manifest := writeLabFixture(t, dir, "lab.json", `{"network":"obtctestnet","nodes":[]}`, 0)
	broken := writeLabFixture(t, dir, "devnet.json", "{", 0)
	for _, tc := range []struct {
		name    string
		flags   []string
		code    int
		startup string
		health  int
	}{
		{"lab", []string{"--testnet-lab", "--lab-manifest=" + manifest}, 0, "Testnet Lab dashboard", http.StatusOK},
		{"lab missing", []string{"--testnet-lab", "--lab-manifest=" + manifest + ".missing"}, 1, "lab manifest unavailable", 0},
		{"devnet invalid", []string{"--devnet", "--devnet-manifest=" + broken}, 0, "Devnet dashboard", http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, diagnostics bytes.Buffer
			var calls int
			code := runStatus(append(tc.flags, "--listen=127.0.0.1:0"), &out, &diagnostics, func(addr string, h http.Handler) error {
				calls++
				if addr != "127.0.0.1:0" {
					t.Errorf("address %q", addr)
				}
				for _, path := range []string{"/healthz", "/status", "/absent"} {
					w := httptest.NewRecorder()
					h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
					want := map[string]int{"/healthz": tc.health, "/status": http.StatusOK, "/absent": http.StatusNotFound}[path]
					if w.Code != want {
						t.Errorf("%s returned %d want %d", path, w.Code, want)
					}
				}
				return nil
			})
			wantCalls := 0
			if tc.health != 0 {
				wantCalls = 1
			}
			if code != tc.code || calls != wantCalls || out.Len() != 0 || !strings.Contains(diagnostics.String(), tc.startup) {
				t.Fatalf("exit %d, calls %d, diagnostics=%s", code, calls, diagnostics.String())
			}
		})
	}
}

type statusClosedWriter struct{}

func (statusClosedWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestStatusCommandOutputFailure(t *testing.T) {
	for _, option := range []string{"--help", "--version"} {
		var errOut bytes.Buffer
		code := runStatus([]string{option}, statusClosedWriter{}, &errOut, nil)
		if code != 1 || !strings.Contains(errOut.String(), io.ErrClosedPipe.Error()) {
			t.Errorf("%s exit %d: %s", option, code, errOut.String())
		}
	}
}
