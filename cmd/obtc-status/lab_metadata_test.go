// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"maps"
	"testing"
)

// Report metadata is a projection of manifest input. Exercise the
// projection directly, without opening connections or loading a real
// configuration.
func TestLabReportMetadata(t *testing.T) {
	var m labManifest
	if err := json.Unmarshal([]byte(`{
		"nodes":[{"name":"first","role":"seed","rpc_server":"node","use_tls":true,"log_path":"node.log",
			"rpc_user":"placeholder","rpc_pass":"placeholder","rpc_user_env":"SETTING","rpc_pass_env":"SETTING"}],
		"user_wallets":[{"name":"second","behavior":"hold","rpc_server":"wallet","agent_rpc_server":"agent","log_path":"wallet.log",
			"rpc_user":"placeholder","rpc_pass":"placeholder","rpc_user_env":"SETTING","rpc_pass_env":"SETTING"}]
	}`), &m); err != nil {
		t.Fatal(err)
	}
	n, w := m.Nodes[0], m.UserWallets[0]
	nodeInfo := map[string]any{"name": "first", "role": "seed", "rpc_server": "node", "use_tls": true, "log_path": "node.log"}
	walletInfo := map[string]any{"name": "second", "behavior": "hold", "rpc_server": "wallet", "agent_rpc_server": "agent", "log_path": "wallet.log"}
	for _, tc := range []struct {
		label, key string
		report     any
		want       map[string]any
	}{
		{"node", "node", labNodeSnapshot{Node: n}, nodeInfo},
		{"wallet", "wallet", labWalletSnapshot{Wallet: w}, walletInfo},
		{"expiry", "node", labExpiryIndexDetail{Node: n}, nodeInfo},
		{"REAP", "node", labReapDetail{Node: n}, nodeInfo},
		{"commitment", "node", labCommitmentDetail{Node: n}, nodeInfo},
	} {
		raw, err := json.Marshal(tc.report)
		if err != nil {
			t.Fatal(err)
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(obj[tc.key], &fields); err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(fields, tc.want) {
			t.Errorf("%s metadata includes an unexpected field or lost a public field", tc.label)
		}
	}
	if n.RPCUser != "placeholder" || w.RPCPass != "placeholder" || n.RPCPassEnv != "SETTING" || w.RPCUserEnv != "SETTING" {
		t.Error("manifest input fields changed")
	}
}
