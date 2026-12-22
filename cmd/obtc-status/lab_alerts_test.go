// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"math"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
)

func labAlertNode(name string, height int32, hash string) labNodeSnapshot {
	return labNodeSnapshot{
		Node: labNode{Name: name}, Healthy: true,
		Snapshot: &statusSnapshot{
			Chain:            chainStatus{Blocks: height, BestBlockHash: hash},
			ExpiryIndex:      expiryIndexStatus{Available: true, ExpiryIndexStatsResult: btcjson.ExpiryIndexStatsResult{TipHeight: height}},
			ExpiryCommitment: expiryCommitmentStatus{Available: true, Enabled: true, Active: true},
		},
	}
}

func TestLabActivationAlerts(t *testing.T) {
	for _, net := range []*chaincfg.Params{&chaincfg.ObtcMainNetParams, &chaincfg.ObtcMainNet72hParams, &chaincfg.ObtcRegTestParams, &chaincfg.ObtcTestNetParams} {
		t.Run(net.Name, func(t *testing.T) {
			ep := chaincfg.GetExpiryParams(net)
			for _, height := range []int32{99, 100, ep.EnableAtHeight - 1, ep.EnableAtHeight, ep.ExpiryCommitmentEnableAtHeight - 1, ep.ExpiryCommitmentEnableAtHeight} {
				node := labAlertNode("sample", height, labTipID)
				node.Snapshot.ExpiryIndex.Disabled = true
				node.Snapshot.ExpiryCommitment.Active = false
				s := &testnetLabSnapshot{Network: net.Name, Nodes: []labNodeSnapshot{node}}
				alerts := evaluateLabAlerts(s, &labManifest{Network: net.Name})
				if hasLabAlert(alerts, "expiryindex_unavailable") != (height >= ep.EnableAtHeight) || hasLabAlert(alerts, "expiry_commitment_inactive") != (height >= ep.ExpiryCommitmentEnableAtHeight) {
					t.Errorf("wrong alerts at %d: %+v", height, alerts)
				}
			}
		})
	}
}

func TestLabIndexLagBounds(t *testing.T) {
	for _, tc := range []struct {
		best, tip             int32
		severity, code, delta string
	}{
		{110, 109, "", "", ""},
		{110, 108, "warning", "expiryindex_lag", "2 blocks"},
		{110, 107, "warning", "expiryindex_lag", "3 blocks"},
		{110, 106, "critical", "expiryindex_lag", "4 blocks"},
		{110, 111, "warning", "expiryindex_ahead", "1 block"},
		{math.MaxInt32, -1, "critical", "expiryindex_lag", "2147483648 blocks"},
	} {
		n := labAlertNode("one", tc.best, labTipID)
		n.Snapshot.ExpiryIndex.TipHeight = tc.tip
		alerts := evaluateLabAlerts(&testnetLabSnapshot{Nodes: []labNodeSnapshot{n}}, &labManifest{Network: "obtcregtest"})
		if tc.code == "" {
			if len(alerts) != 0 {
				t.Errorf("unexpected alerts %+v", alerts)
			}
			continue
		}
		if len(alerts) != 1 || alerts[0].Severity != tc.severity || alerts[0].Code != tc.code || !strings.Contains(alerts[0].Message, tc.delta) {
			t.Errorf("heights %d/%d: %+v", tc.best, tc.tip, alerts)
		}
	}
}

func TestLabUnknownActivationNetwork(t *testing.T) {
	node := labAlertNode("sample", 144, labTipID)
	node.Snapshot.ExpiryIndex.Disabled = true
	alerts := evaluateLabAlerts(&testnetLabSnapshot{Network: "unknown", Nodes: []labNodeSnapshot{node}}, &labManifest{})
	if len(alerts) != 1 || alerts[0].Code != "unknown_network" {
		t.Errorf("unexpected network alerts %+v", alerts)
	}
}

func TestLabHashDisagreement(t *testing.T) {
	a, b := labTipID, strings.Repeat("b", 64)
	missing := labAlertNode("off", 101, b)
	missing.Healthy = false
	for _, tc := range []struct {
		name      string
		nodes     []labNodeSnapshot
		conflicts int
	}{
		{"same tip", []labNodeSnapshot{labAlertNode("one", 101, a), labAlertNode("two", 101, a)}, 0},
		{"case", []labNodeSnapshot{labAlertNode("one", 101, a), labAlertNode("two", 101, strings.ToUpper(a))}, 0},
		{"other height", []labNodeSnapshot{labAlertNode("one", 101, a), labAlertNode("two", 102, b)}, 0},
		{"offline", []labNodeSnapshot{labAlertNode("one", 101, a), missing}, 0},
		{"same height different tips", []labNodeSnapshot{labAlertNode("one", 101, a), labAlertNode("two", 101, b)}, 1},
		{"one conflict per height", []labNodeSnapshot{labAlertNode("first", 101, a), labAlertNode("two", 101, b), labAlertNode("three", 101, b), labAlertNode("four", 102, b), labAlertNode("five", 102, a)}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &testnetLabSnapshot{Network: "obtctestnet", Nodes: tc.nodes}
			alerts := evaluateLabAlerts(s, &labManifest{})
			var conflicts int
			for _, alert := range alerts {
				if alert.Code == "node_tip_disagreement" {
					conflicts++
					if alert.Severity != "critical" || !strings.Contains(alert.Message, "height 10") {
						t.Errorf("incomplete alert %+v", alert)
					}
				}
			}
			if conflicts != tc.conflicts {
				t.Errorf("wanted %d conflicts, got %+v", tc.conflicts, alerts)
			}
		})
	}
}
