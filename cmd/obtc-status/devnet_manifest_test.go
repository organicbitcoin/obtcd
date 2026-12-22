// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestDashboardDistinguishesMissingAndInvalidManifests(t *testing.T) {
	s, _ := dashboardWithNodes(t, makeNodeSnapshot("a", 10, 2), makeNodeSnapshot("b", 10, 3))
	report := s.collectSnapshot(context.Background())
	if !report.Summary.Synced || len(report.Warnings) == 0 || len(report.Nodes) != 2 {
		t.Fatalf("missing file should show planned nodes: %+v", report)
	}
	for name, edit := range map[string]func(*devnetManifest){
		"wrong network":      func(m *devnetManifest) { m.Network = "obtctestnet" },
		"empty network":      func(m *devnetManifest) { m.Network = "" },
		"wrong count":        func(m *devnetManifest) { m.NodeCount++ },
		"empty":              func(m *devnetManifest) { m.Nodes = nil },
		"empty name":         func(m *devnetManifest) { m.Nodes[0].Name = " " },
		"duplicate name":     func(m *devnetManifest) { m.Nodes[0].Name = m.Nodes[1].Name },
		"duplicate endpoint": func(m *devnetManifest) { m.Nodes[0].RPCServer = m.Nodes[1].RPCServer },
		"missing endpoint":   func(m *devnetManifest) { m.Nodes[0].RPCServer = "" },
		"invalid port":       func(m *devnetManifest) { m.Nodes[0].RPCServer = "localhost:0" },
		"broken JSON":        nil,
	} {
		t.Run(name, func(t *testing.T) {
			data := []byte("{")
			if edit != nil {
				m := plannedManifest(s.cfg)
				edit(m)
				var err error
				data, err = json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(s.manifestPath, data, 0600); err != nil {
				t.Fatal(err)
			}
			report := s.collectSnapshot(context.Background())
			if report.Summary.HealthyNodes != 0 || report.Summary.Synced || len(report.Nodes) != 0 ||
				len(report.Warnings) == 0 || strings.Contains(strings.Join(report.Warnings, " "), "planned") {
				t.Errorf("substituted healthy nodes for invalid manifest: %+v", report.Summary)
			}
			w := httptest.NewRecorder()
			s.routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			if w.Code != http.StatusServiceUnavailable {
				t.Errorf("health returned %d", w.Code)
			}
		})
	}
}

func TestDashboardUsesActualManifestLayout(t *testing.T) {
	s, _ := dashboardWithNodes(t, makeNodeSnapshot("a", 4, 1), makeNodeSnapshot("b", 4, 1))
	manifest := plannedManifest(s.cfg)
	manifest.Nodes[0].RPCServer = "[::1]:2345"
	manifest.Nodes[0], manifest.Nodes[1] = manifest.Nodes[1], manifest.Nodes[0]
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.manifestPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	report := s.collectSnapshot(context.Background())
	if !report.Summary.Synced || len(report.Warnings) != 0 || len(report.Nodes) != 2 ||
		report.Nodes[0].Node.Name != "node2" || report.Nodes[1].Node.RPCServer != "[::1]:2345" {
		t.Fatalf("manifest lost: %+v", report)
	}
}
