// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func labServerForManifest(t *testing.T, data string) *testnetLabServer {
	t.Helper()
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := newTestnetLabServer(&config{LabManifest: path, NetworkName: "obtctestnet", ObtcTestNet: true,
		Refresh: time.Second, RPCTimeout: time.Second, LabLogTailLines: 20})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func readDashboard(h http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

func TestLabManifestChangesAffectAllReaders(t *testing.T) {
	s := labServerForManifest(t, `{"network":"obtctestnet","nodes":[]}`)
	h := s.routes()
	for _, path := range []string{"/", "/status", "/alerts", "/logs", "/healthz"} {
		w := readDashboard(h, path)
		if w.Code != http.StatusOK || w.Body.Len() == 0 {
			t.Errorf("%s returned %d %s", path, w.Code, w.Body.String())
		}
		if path == "/status" {
			var report testnetLabSnapshot
			if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil || report.Network != "obtctestnet" {
				t.Errorf("status %+v err=%v", report, err)
			}
		}
	}
	for _, path := range []string{"/commitment.json", "/reap.json", "/expiryindex.json"} {
		if w := readDashboard(h, path+"?node=missing"); w.Code != http.StatusBadRequest {
			t.Errorf("%s missing node status %d", path, w.Code)
		}
	}
	if w := readDashboard(h, "/unknown"); w.Code != http.StatusNotFound {
		t.Error("unknown route not rejected")
	}

	for _, data := range []string{
		`{"network":"obtcregtest","nodes":[]}`,
		`{"network":"obtctestnet","nodes":[{"name":"a"},{"name":"a"}]}`,
		`{"network":"obtctestnet","nodes":[{"name":" "}]}`,
		"null",
		"{",
	} {
		if err := os.WriteFile(s.manifestPath, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/", "/status", "/alerts", "/logs", "/healthz", "/commitment", "/commitment.json", "/expiryindex", "/expiryindex.json", "/reap", "/reap.json"} {
			w := readDashboard(h, path)
			if w.Code != http.StatusServiceUnavailable || strings.TrimSpace(w.Body.String()) == "" {
				t.Errorf("%s accepted inconsistent lab config %q, HTTP %d", path, data, w.Code)
			}
		}
	}
	if err := os.WriteFile(s.manifestPath, []byte(`{"nodes":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if w := readDashboard(h, "/status"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "defaulting to obtctestnet") {
		t.Error("did not recover from a corrected legacy manifest")
	}
}

func TestLabWarningThresholdOutsideCriticalRange(t *testing.T) {
	for _, tc := range []struct {
		warn, critical int
		unreachable    bool
	}{
		{60, 120, false}, {120, 60, true}, {0, 60, true}, {0, 0, false},
	} {
		data, err := json.Marshal(labManifest{Network: "obtctestnet",
			NoBlockWarningSeconds: tc.warn, NoBlockCriticalSeconds: tc.critical})
		if err != nil {
			t.Fatal(err)
		}
		s := labServerForManifest(t, string(data))
		w := readDashboard(s.routes(), "/status")
		var report testnetLabSnapshot
		if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil || w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		if strings.Contains(strings.Join(report.Warnings, " "), "no_block_warning_seconds") != tc.unreachable {
			t.Errorf("thresholds %d/%d returned warnings %v", tc.warn, tc.critical, report.Warnings)
		}
	}
}
