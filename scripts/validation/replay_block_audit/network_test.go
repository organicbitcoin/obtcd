// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"io"
	"testing"
)

func TestNetworkAliasRPCDefaults(t *testing.T) {
	for _, test := range []struct {
		arg, name, port string
	}{
		{"obtc-regtest", "obtcregtest", "29528"},
		{"obtc-testnet", "obtctestnet", "19528"},
		{"  OBTC-mainnet  ", "obtcmainnet", "9528"},
		{"obtc-mainnet-72h", "obtcmainnet72h", "39528"},
		{"testnet3", "testnet3", "18334"}, {"testnet", "testnet3", "18334"},
		{"mainnet", "mainnet", "8334"}, {"regtest", "regtest", "18334"},
	} {
		for _, arg := range []string{test.arg, test.name} {
			for _, host := range []string{"", "localhost:19090"} {
				cfg, err := parseFlags(offlineArgs("-network="+arg, "-rpchost="+host), io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				net := cfg.Network
				if host == "" {
					host = "127.0.0.1:" + test.port
				}
				if net.Name != test.name || cfg.RPCHost != host {
					t.Errorf("alias %q resolved to host %q, want %q", arg, cfg.RPCHost, host)
				}
			}
		}
	}
	if _, err := parseFlags(offlineArgs("-network=unrecognized"), io.Discard); err == nil {
		t.Error("selected fallback port for an unknown network")
	}
}
