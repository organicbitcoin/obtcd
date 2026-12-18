// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"flag"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
)

func TestExportConfig(t *testing.T) {
	if _, err := parseConfig([]string{"--help"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("help: %v", err)
	}
	for _, args := range [][]string{
		{}, {"--source=unknown"}, {"--rpcuser=user"},
		{"--source=btcd-db"}, {"--source=btcd-db", "--dbpath=blocks"},
		{"--input=x", "--page-size=-1"}, {"--input=x", "--preview-shard-span=0"},
		{"--input=x", "--start-height=-1"}, {"--input=x", "--end-height=-2"},
		{"--input=x", "--fork-height=-2"}, {"--input=x", "--reap-start-height=-2"},
		{"--input=x", "--network=other"}, {"--input=x", "--no-preview"},
		{"--input=x", "unexpected"}, {"--input=x", "--invalid-option"},
		{"--input=x", "--start-height=100", "--end-height=99"},
		{"--input=x", "--start-height=2147483648"},
		{"--input=x", "--end-height=2147483648"},
		{"--input=x", "--fork-height=4294967297"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			if _, err := parseConfig(args); err == nil {
				t.Error("accepted invalid configuration")
			}
		})
	}

	for _, network := range []struct {
		alias, port string
		params      *chaincfg.Params
		delay       uint64
	}{
		{"obtc-mainnet", "9528", &chaincfg.ObtcMainNetParams, 2016},
		{"obtc-mainnet-72h", "39528", &chaincfg.ObtcMainNet72hParams, 24},
		{"obtc-testnet", "19528", &chaincfg.ObtcTestNetParams, 120},
		{"obtc-regtest", "29528", &chaincfg.ObtcRegTestParams, 12},
	} {
		for _, name := range []string{network.params.Name, " " + strings.ToUpper(network.alias) + " "} {
			cfg, err := parseConfig([]string{"--input=x", "--network=" + name, "--start-height=2147483647", "--end-height=2147483647", "--fork-height=2147483647"})
			if err != nil {
				t.Fatal(err)
			}
			params, err := resolveParams(cfg.Network)
			if err != nil || params != network.params || cfg.RPCServer != "127.0.0.1:"+network.port || !cfg.EndHeightSet || reapStartHeight(cfg, network.params) != uint64(math.MaxInt32)+network.delay {
				t.Errorf("wrong network or heights for %q: rpc=%q, height=%d", name, cfg.RPCServer, reapStartHeight(cfg, network.params))
			}
		}
	}
}

func TestExportHeightBounds(t *testing.T) {
	for _, tc := range []struct {
		name       string
		tip        int32
		window     uint64
		start, end int
		explicit   bool
		want       int
	}{
		{"default", 7, 144, 0, 0, false, 151},
		{"inclusive", 7, 144, 151, 151, true, 151},
		{"last", math.MaxInt32 - 1, 1, 0, 0, false, math.MaxInt32},
		{"past limit", math.MaxInt32, 1, 0, 0, false, -1},
		{"wrap", 7, math.MaxUint64, 0, 0, false, -1},
		{"high bit", 0, 1 << 63, 0, 0, false, -1},
		{"no window", 7, 0, 0, 0, false, -1},
		{"explicit without window", 7, 0, 0, 2, true, 2},
		{"start after default", 7, 1, 9, 0, false, -1},
		{"inverted", 7, 144, 9, 8, true, -1},
		{"negative tip", -1, 144, 0, 0, false, -1},
		{"negative start", 7, 144, -1, 0, false, -1},
		{"negative end", 7, 144, 0, -1, true, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config{StartHeight: tc.start, EndHeight: tc.end, EndHeightSet: tc.explicit}
			info := &btcjson.GetBlockChainInfoResult{Blocks: tc.tip}
			stats := &btcjson.ExpiryIndexStatsResult{NetworkParams: &btcjson.ExpiryParamsResult{WindowBlocks: tc.window}}
			for _, source := range []string{"rpc", "db"} {
				var end int
				var err error
				if source == "rpc" {
					end, err = resolveEndHeight(cfg, info, stats)
				} else {
					end, err = cfg.scanEnd(tc.tip, tc.window)
				}
				if (err != nil) != (tc.want == -1) || (err == nil && end != tc.want) {
					t.Errorf("%s end=%d, error=%v, expected %d", source, end, err, tc.want)
				}
			}
		})
	}
	if _, err := resolveEndHeight(&config{}, &btcjson.GetBlockChainInfoResult{}, &btcjson.ExpiryIndexStatsResult{}); err == nil {
		t.Error("defaulted unknown expiry window")
	}
	if strconv.IntSize == 64 {
		high := int64(math.MaxInt32) + 1
		cfg := &config{EndHeight: int(high), EndHeightSet: true}
		if _, err := cfg.scanEnd(7, 10); err == nil {
			t.Error("truncated direct end height")
		}
	}
}

func TestExportNetworkAliases(t *testing.T) {
	for name, want := range map[string]wire.BitcoinNet{
		"mainnet": wire.MainNet, " MAIN ": wire.MainNet,
		"testnet3": wire.TestNet3, "testnet": wire.TestNet3, "testnet4": wire.TestNet4,
		"regtest": wire.TestNet, "regression": wire.TestNet, "simnet": wire.SimNet,
	} {
		if got, err := resolveDBNet(name); err != nil || got != want {
			t.Errorf("%s got %v, %v", name, got, err)
		}
	}
	if _, err := resolveDBNet("other"); err == nil {
		t.Fatal("accepted unknown database network")
	}
	if got := cleanHash("  bad/hash. "); got != "bad-hash-" {
		t.Errorf("hash %q", got)
	}
	if got := cleanHash("  "); got != "unknown" {
		t.Errorf("empty hash %q", got)
	}
}
