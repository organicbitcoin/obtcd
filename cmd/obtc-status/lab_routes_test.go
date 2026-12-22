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
	"slices"
	"strings"
	"sync/atomic"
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

func dashboardAction(h http.Handler, method, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/action", strings.NewReader(body))
	r.RemoteAddr = "[::1]:4000"
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestDashboardMalformedActionPreservesPreviousResult(t *testing.T) {
	lab := labServerForManifest(t, `{"nodes":[]}`)
	runner := &fakeDevnetActionRunner{}
	dev := &devnetServer{runner: runner, cfg: &config{}}
	for _, view := range []struct {
		h     http.Handler
		store *lastActionStore
	}{
		{lab.routes(), &lab.lastActionStore}, {dev.routes(), &dev.lastActionStore},
	} {
		view.store.setLastAction(&devnetActionResult{Action: "previous"})
		for _, tc := range []struct {
			method, body string
			code         int
		}{
			{http.MethodGet, "", http.StatusMethodNotAllowed},
			{http.MethodPost, "action=%", http.StatusBadRequest},
		} {
			w := dashboardAction(view.h, tc.method, tc.body)
			if w.Code != tc.code || view.store.getLastAction().Action != "previous" || runner.lastAction != "" {
				t.Errorf("method=%s body=%q got %d last=%+v", tc.method, tc.body, w.Code, view.store.getLastAction())
			}
		}
	}
}

// Exercise form handling and result publication with a fixture script only.
func TestLabActionResponses(t *testing.T) {
	_, lab := localActionRunners(t)
	h := lab.routes()
	for _, tc := range []struct {
		body, label, output, problem string
		args                         []string
	}{
		{"action=refresh", "refresh", "snapshot refreshed", "", nil},
		{"action=+health-check+", "health-check", "obtcregtest|local fixture.json", "", []string{"health-check"}},
		{"action=fetch-logs", "fetch-logs", "fixture logs 200", "", []string{"fetch-logs", "200"}},
		{"action=fetch-logs&lines=42", "fetch-logs", "fixture logs 42", "", []string{"fetch-logs", "42"}},
		{"action=fetch-logs&lines=abc", "fetch-logs", "", "invalid log line count", nil},
		{"action=unrecognized", "unrecognized", "", "unsupported lab action", nil},
		{"action=capture-evidence", "capture-evidence", "diagnostic\n", "exit status 9", []string{"capture-evidence"}},
	} {
		t.Run(tc.body, func(t *testing.T) {
			w := dashboardAction(h, http.MethodPost, tc.body)
			if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
				t.Fatalf("redirect %d %v", w.Code, w.Header())
			}
			r := lab.getLastAction()
			if r == nil || r.At.IsZero() || r.Action != tc.label || !slices.Equal(r.Args, tc.args) ||
				r.Success != (tc.problem == "") || r.Output != tc.output || r.Error != tc.problem {
				t.Errorf("unexpected last action %+v", r)
			}
		})
	}
}

func TestExpiryQueryValidationBeforeRPC(t *testing.T) {
	var calls atomic.Int32
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer rpc.Close()
	host := strings.TrimPrefix(rpc.URL, "http://")
	lab := labServerForManifest(t, `{"nodes":[{"name":"only","rpc_server":"`+host+`"}]}`).routes()
	diagnostics := &fakeDevnetDiagnosticsSource{}
	dev := (&devnetServer{diagnostics: diagnostics,
		cfg: &config{Devnet: true, DevnetNodes: 1, NetworkName: "obtcregtest"}}).routes()
	for query, want := range map[string]string{
		"start=-1": "height parameter", "end=2147483648": "height parameter",
		"start=x": "height parameter", "start=2&end=1": "end height",
		"limit=0": "limit must be", "limit=5001": "limit must be", "limit=x": "limit must be",
	} {
		t.Run(query, func(t *testing.T) {
			w := readDashboard(lab, "/expiryindex.json?"+query)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), want) {
				t.Errorf("query %s returned %d %q", query, w.Code, w.Body.String())
			}
			for _, h := range []http.Handler{lab, dev} {
				checkDashboardHTML(t, h, "/expiryindex?"+query, []string{want}, nil)
			}
		})
	}
	if calls.Load() != 0 || diagnostics.lastExpiryNode.Name != "" {
		t.Fatal("invalid range reached the node")
	}
	// A valid request against the offline fixture is a service failure.
	w := readDashboard(lab, "/expiryindex.json?start=0&end=0&limit=5000")
	if w.Code != http.StatusServiceUnavailable || calls.Load() == 0 {
		t.Fatalf("unavailable status %d, RPCs %d", w.Code, calls.Load())
	}
}

func TestLabReapCountValidation(t *testing.T) {
	h := labServerForManifest(t, `{"nodes":[{"name":"only"}]}`).routes()
	for _, n := range []string{"-1", "0", "201", "1.5", "bad", "18446744073709551616"} {
		url := "?count=" + n
		w := readDashboard(h, "/reap.json"+url)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "block count") {
			t.Errorf("count %s JSON status %d: %s", n, w.Code, w.Body.String())
		}
		checkDashboardHTML(t, h, "/reap"+url, []string{"block count"}, []string{"Recent REAP Blocks"})
	}
	for raw, want := range map[string]int{" 1 ": 1, "200": 200, "": 20} {
		got, err := parseReapHistoryCount(raw)
		if err != nil || got != want {
			t.Errorf("count %q: %d %v", raw, got, err)
		}
	}
}
