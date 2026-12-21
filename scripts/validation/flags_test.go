// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"io"
	"math"
	"testing"
)

func TestRejectedArguments(t *testing.T) {
	// No credentials or host, even if a bad argument were accepted.
	for _, arg := range []string{
		"-start=-2", "-end=-2", "-start=2147483648", "-end=4294967296",
		"-start=18446744073709551616", "unexpected", "-unknown",
	} {
		output, code := validatorCommand(t, &Config{}, arg)
		if code != 2 || bytes.Contains(output, []byte("RPC username and password are required")) {
			t.Errorf("%s reached config validation, exit %d: %s", arg, code, output)
		}
	}
	output, code := validatorCommand(t, &Config{}, "-h")
	if code != 0 || !bytes.Contains(output, []byte("-start")) {
		t.Errorf("help failed, exit %d: %s", code, output)
	}
}

func TestHeightFlags(t *testing.T) {
	cfg, err := parseFlags([]string{"-start=0", "-end=2147483647"}, io.Discard)
	if err != nil || !cfg.StartSet || !cfg.EndSet || cfg.StartHeight != 0 || cfg.EndHeight != math.MaxInt32 {
		t.Fatalf("inclusive limits: %+v, %v", cfg, err)
	}
	for _, args := range [][]string{nil, {"-start=-1", "-end=-1"}} {
		cfg, err := parseFlags(args, io.Discard)
		if err != nil || cfg.StartSet || cfg.EndSet {
			t.Errorf("automatic range: %+v, %v", cfg, err)
		}
	}
}

func TestDefaultRPCHost(t *testing.T) {
	for net, port := range map[string]string{
		"mainnet": "8334", "testnet": "18334", "regtest": "18334",
		"obtcmainnet": "9528", "obtcregtest": "29528", "obtctestnet": "19528", "obtcmainnet72h": "39528",
	} {
		for _, host := range []string{"", "127.0.0.1:8000"} {
			cfg, err := parseFlags([]string{"-network=" + net, "-rpchost=" + host}, io.Discard)
			if host == "" {
				host = "localhost:" + port
			}
			if err != nil || cfg.RPCHost != host || cfg.Network != net {
				t.Errorf("network %s: %+v, %v", net, cfg, err)
			}
		}
	}
}

func TestHelpWriteFailure(t *testing.T) {
	if _, err := parseFlags([]string{"-h"}, closedStream{}); err != io.ErrClosedPipe {
		t.Errorf("help failed with %v", err)
	}
}
