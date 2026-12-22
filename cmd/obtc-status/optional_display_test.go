// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
)

func checkDashboardHTML(t *testing.T, h http.Handler, path string, want, omit []string) {
	t.Helper()
	w := readDashboard(h, path)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "</html>") {
		t.Fatalf("%s returned %d or incomplete HTML", path, w.Code)
	}
	for _, s := range want {
		if !strings.Contains(w.Body.String(), s) {
			t.Errorf("%s missing %q", path, s)
		}
	}
	for _, s := range omit {
		if strings.Contains(w.Body.String(), s) {
			t.Errorf("%s displayed %q", path, s)
		}
	}
}

func TestOptionalMeasurementsInHTML(t *testing.T) {
	for _, mode := range []string{"measured", "disabled", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			f := statusFixture(labTipID)
			switch mode {
			case "disabled":
				f.results["getexpiryindexstats"] = btcjson.ExpiryIndexStatsResult{Disabled: true}
				f.results["getexpirycommitment"] = btcjson.GetExpiryCommitmentResult{}
				f.results["getreapplan"] = btcjson.GetReapPlanResult{Reason: "feature disabled"}
			case "unavailable":
				for _, key := range []string{"getexpiryindexstats", "getexpirycommitment", "getreapplan"} {
					f.errs[key] = errors.New("fixture unavailable")
				}
			}
			c := &statusCollector{rpc: f}
			s := &statusServer{collector: c, timeout: time.Second}
			metrics := []string{"Total UTXOs</th><td>123", "Tip Height</th><td>144", "Picked</th><td>0"}
			if mode == "measured" {
				checkDashboardHTML(t, s.routes(), "/", metrics, nil)
			} else {
				checkDashboardHTML(t, s.routes(), "/", []string{"Blocks</th><td>144"}, []string{"Total UTXOs</th><td>0", "Tip Height</th><td>0", "Picked</th><td>0"})
			}
			st, err := c.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			dev := &devnetServer{cfg: &config{NetworkName: "obtcregtest", Devnet: true, DevnetNodes: 1},
				manifestPath: t.TempDir() + "/missing", timeout: time.Second,
				source: &fakeNodeSnapshotSource{snapshots: map[string]*statusSnapshot{"node1": st}}}
			commitment := map[string]string{"measured": "Inactive", "disabled": "Disabled", "unavailable": "N/A"}[mode]
			picked := map[string]string{"measured": "0", "disabled": "Disabled", "unavailable": "N/A"}[mode]
			want := []string{"Commitment</span><strong>" + commitment + "</strong>", "REAP Picked</span><strong>" + picked + "</strong>"}
			if mode == "unavailable" {
				want = append(want, "node1: getreapplan failed")
			}
			checkDashboardHTML(t, dev.routes(), "/", want, nil)
		})
	}
}

func TestLabMissingPlanShownInHTML(t *testing.T) {
	s, node := labDetailFixture(t, 144, func(method string, _ int, _ []json.RawMessage, v any) any {
		if method == "getreapplan" {
			return nil
		}
		return v
	})
	data, err := json.Marshal(labManifest{Network: s.cfg.NetworkName, Nodes: []labNode{node}})
	if err != nil {
		t.Fatal(err)
	}
	s.manifestPath = writeLabFixture(t, t.TempDir(), "display.json", string(data), 0)
	h := s.routes()
	checkDashboardHTML(t, h, "/", []string{"fixture: getreapplan failed", "<td>n/a</td>"}, nil)
	checkDashboardHTML(t, h, "/commitment", []string{"REAP Picked</th><td>Unavailable"}, []string{"REAP Picked</th><td>0"})
}
