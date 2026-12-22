// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func dashboardWithNodes(t *testing.T, nodes ...*statusSnapshot) (*devnetServer, *fakeNodeSnapshotSource) {
	t.Helper()
	root := t.TempDir()
	cfg := &config{Devnet: true, DevnetNodes: len(nodes), NetworkName: "obtcregtest", RPCTimeout: time.Second,
		DevnetManifest: filepath.Join(root, "manifest.json"), DevnetScript: filepath.Join(root, "scripts", "devnet-up.sh")}
	s, err := newDevnetServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeNodeSnapshotSource{snapshots: make(map[string]*statusSnapshot), errs: make(map[string]error)}
	for i, n := range plannedManifest(cfg).Nodes {
		f.snapshots[n.Name] = nodes[i]
	}
	s.source = f
	return s, f
}

func TestDashboardSyncRequiresMatchingTips(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*statusSnapshot)
		synced  bool
		healthy int
	}{
		{"same", func(*statusSnapshot) {}, true, 2},
		{"competing tip", func(s *statusSnapshot) { s.Chain.BestBlockHash = "another-hash" }, false, 2},
		{"empty tip", func(s *statusSnapshot) { s.Chain.BestBlockHash = "" }, false, 1},
		{"different network", func(s *statusSnapshot) { s.Chain.Name = "obtctestnet" }, false, 1},
		{"lower height", func(s *statusSnapshot) { s.Chain.Blocks-- }, false, 2},
		{"negative height", func(s *statusSnapshot) { s.Chain.Blocks = -1 }, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			one := makeNodeSnapshot("one", math.MaxInt32, 10)
			two := makeNodeSnapshot("two", math.MaxInt32, 20)
			tc.change(two)
			s, _ := dashboardWithNodes(t, one, two)
			r := s.collectSnapshot(context.Background())
			sum := r.Summary
			if sum.Synced != tc.synced || sum.HealthyNodes != tc.healthy || sum.ConfiguredNodes != 2 ||
				sum.BestHeight != math.MaxInt32 || sum.HeightSpread < 0 {
				t.Errorf("summary %+v warnings=%v", sum, r.Warnings)
			}
			if tc.healthy == 1 && (sum.TotalMempoolTxs != 10 || r.Nodes[1].Error == "" || r.Nodes[1].Snapshot != nil) {
				t.Errorf("invalid node affected totals: %+v", r)
			}
			if tc.name == "competing tip" && !strings.Contains(strings.Join(r.Warnings, " "), "different block hashes") {
				t.Errorf("no disagreement warning %v", r.Warnings)
			}
		})
	}
}

func TestDashboardUnavailableNodes(t *testing.T) {
	s, f := dashboardWithNodes(t, makeNodeSnapshot("one", 1, 2), makeNodeSnapshot("two", 1, 3))
	f.errs["node1"] = errors.New("offline")
	r := s.collectSnapshot(context.Background())
	if r.Summary.Synced || r.Summary.HealthyNodes != 1 || r.Summary.TotalMempoolTxs != 3 {
		t.Errorf("partial report %+v", r)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r = s.collectSnapshot(ctx)
	if r.Summary.HealthyNodes != 0 || r.Summary.Synced || len(r.Nodes) != 2 {
		t.Errorf("cancelled report %+v", r)
	}
	f.snapshots["node2"] = nil
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no healthy nodes returned %d", rec.Code)
	}
}
