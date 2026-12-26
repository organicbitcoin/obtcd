// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// Use in-memory responses for all metrics, including zero balances
// and partial RPC outages. No wallet process or file is needed.
func TestLabWalletMeasurementAvailability(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		change                           string
		reply                            any
		healthy, blocks, balance, expiry bool
		lag                              bool
	}{
		{"all zero", "", nil, true, true, true, true, true},
		{"synced", "getblockcount", 120, true, true, true, true, false},
		{"unreachable", "getinfo", nil, false, false, false, false, false},
		{"no height", "getblockcount", nil, true, false, true, true, false},
		{"negative height", "getblockcount", -1, true, false, true, true, false},
		{"no balance", "getbalance", nil, true, true, false, true, true},
		{"no expiry", "obtc.getexpiry", nil, true, true, true, false, true},
		{"empty expiry", "obtc.getexpiry", map[string]any{}, true, true, true, false, true},
		{"missing height", "obtc.getexpiry", map[string]any{"window_blocks": 144}, true, true, true, false, true},
		{"negative expiry height", "obtc.getexpiry", map[string]any{"tip_height": -1, "window_blocks": 144}, true, true, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, node := labDetailFixture(t, 120, func(method string, n int, args []json.RawMessage, v any) any {
				if method == tc.change {
					return tc.reply
				}
				switch method {
				case "getinfo":
					return map[string]any{"blocks": 0}
				case "getblockcount", "getbalance":
					return 0
				case "obtc.getexpiry":
					return map[string]any{"tip_height": 0, "window_blocks": 144, "items": []any{}}
				}
				t.Errorf("unexpected method %s", method)
				return nil
			})
			w := s.collectWallet(context.Background(), labWallet{Name: "sample", RPCServer: node.RPCServer})
			if w.Healthy != tc.healthy {
				t.Fatalf("healthy=%t err=%s", w.Healthy, w.Error)
			}
			if tc.healthy && len(w.Warnings) == 0 && (!tc.blocks || !tc.balance || !tc.expiry) {
				t.Error("missing warning")
			}
			snap := &testnetLabSnapshot{Summary: labSummary{BestHeight: 120}, UserWallets: []labWalletSnapshot{w}}
			alerts := evaluateLabAlerts(snap, &labManifest{})
			if hasLabAlert(alerts, "wallet_sync_lag") != tc.lag {
				t.Errorf("unexpected lag alerts %+v", alerts)
			}
			b, err := json.Marshal(w)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(b, &fields); err != nil {
				t.Fatal(err)
			}
			missing := 0
			for k, want := range map[string]bool{"blocks_available": tc.blocks, "balance_available": tc.balance, "expiry_available": tc.expiry} {
				if fields[k] != want {
					t.Errorf("%s=%v want %v", k, fields[k], want)
				}
				if !want {
					missing++
				}
			}
			var html strings.Builder
			if err := testnetLabTemplate.ExecuteTemplate(&html, "wallet-table", snap.UserWallets); err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(html.String(), "unavailable</td>"); got != missing || strings.Contains(html.String(), "0.00000000</td>") != tc.balance {
				t.Errorf("unavailable columns=%d want %d, rendered %s", got, missing, html.String())
			}
		})
	}
}

func walletExpiryFixture(t *testing.T, response func([]json.RawMessage) any) labWalletSnapshot {
	t.Helper()
	s, node := labDetailFixture(t, 120, func(method string, _ int, args []json.RawMessage, v any) any {
		switch method {
		case "getinfo":
			return map[string]any{"blocks": 120}
		case "getblockcount":
			return 120
		case "getbalance":
			return 0
		case "obtc.getexpiry":
			return response(args)
		}
		t.Errorf("unexpected method %s", method)
		return nil
	})
	return s.collectWallet(context.Background(), labWallet{Name: "sample", RPCServer: node.RPCServer})
}

// Do not turn a missing item or metric into a zero-risk output. The
// independently collected wallet balance and height remain available.
func TestLabWalletExpiryRows(t *testing.T) {
	ok := map[string]any{"status": "ok", "near_expiry_warning": false, "renewal_risk": "ok"}
	expiring := map[string]any{"status": "expiring", "near_expiry_warning": true, "renewal_risk": "near_expiry"}
	expired := map[string]any{"status": "expired", "near_expiry_warning": false, "renewal_risk": "expired"}
	for _, tc := range []struct {
		name  string
		items any
		valid bool
	}{
		{"missing", nil, false},
		{"null", nil, false},
		{"empty", []any{}, true},
		{"complete", []any{ok, expiring, expired}, true},
		{"null entry", []any{expiring, nil}, false},
		{"missing status", []any{expired, map[string]any{"near_expiry_warning": false, "renewal_risk": "ok"}}, false},
		{"missing warning", []any{map[string]any{"status": "ok", "renewal_risk": "ok"}}, false},
		{"missing risk", []any{map[string]any{"status": "expiring", "near_expiry_warning": true}}, false},
		{"unknown status", []any{map[string]any{"status": "unknown", "near_expiry_warning": false, "renewal_risk": "ok"}}, false},
		{"unknown risk", []any{map[string]any{"status": "ok", "near_expiry_warning": false, "renewal_risk": "unknown"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := walletExpiryFixture(t, func([]json.RawMessage) any {
				v := map[string]any{"tip_height": 120, "window_blocks": 144}
				if tc.name != "missing" {
					v["items"] = tc.items
				}
				return v
			})
			if !got.Healthy || !got.BlocksAvailable || !got.BalanceAvailable || got.ExpiryAvailable != tc.valid {
				t.Fatalf("incorrect availability %+v", got)
			}
			if !tc.valid && (len(got.Warnings) == 0 || got.ExpiryWindow != 0 || got.ExpiryItems != 0 ||
				got.ExpiringItems != 0 || got.NearExpiryItems != 0 || got.ExpiredItems != 0 || got.TooLateRenewItems != 0) {
				t.Errorf("published partial expiry metrics %+v", got)
			}
			if tc.name == "complete" && (got.ExpiryItems != 3 || got.ExpiringItems != 1 || got.NearExpiryItems != 1 || got.ExpiredItems != 1) {
				t.Errorf("incorrect expiry counts %+v", got)
			}
		})
	}
}

// Fetch one extra item so exactly 100 outputs and a partial window have
// different reports. The extra item must not affect any displayed count.
func TestLabWalletExpiryWindow(t *testing.T) {
	for _, size := range []int{99, 100, 101, 105} {
		got := walletExpiryFixture(t, func(args []json.RawMessage) any {
			var limit int
			if len(args) != 1 || json.Unmarshal(args[0], &limit) != nil || limit <= 0 {
				t.Errorf("unexpected expiry limit %s", args)
				return nil
			}
			items := make([]any, min(limit, size))
			for i := range items {
				items[i] = map[string]any{"status": "ok", "near_expiry_warning": false, "renewal_risk": "ok"}
			}
			if len(items) > 100 {
				items[100] = map[string]any{"status": "expiring", "near_expiry_warning": true, "renewal_risk": "near_expiry"}
			}
			return map[string]any{"tip_height": 120, "window_blocks": 144, "items": items}
		})
		if !got.ExpiryAvailable || got.ExpiryItems != min(size, 100) || got.ExpiringItems != 0 || got.NearExpiryItems != 0 {
			t.Errorf("size %d incorrect expiry counts %+v", size, got)
		}
		var html strings.Builder
		if err := testnetLabTemplate.ExecuteTemplate(&html, "wallet-table", []labWalletSnapshot{got}); err != nil {
			t.Fatal(err)
		}
		if got.ExpiryTruncated != (size > 100) || strings.Contains(html.String(), "first 100") != got.ExpiryTruncated {
			t.Errorf("size %d missing or spurious limit notice, warnings %v", size, got.Warnings)
		}
	}
}
