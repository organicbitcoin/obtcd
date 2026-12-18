// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStatusRPCAddress(t *testing.T) {
	for _, tc := range []struct{ input, expected string }{
		{"localhost", "localhost:29528"},
		{"host:9001", "host:9001"},
		{"127.0.0.1", "127.0.0.1:29528"},
		{"::1", "[::1]:29528"},
		{"[::1]", "[::1]:29528"},
		{"[::1]:9528", "[::1]:9528"},
		{"fe80::2%en0", "[fe80::2%en0]:29528"},
		{"[fe80::2%en0]", "[fe80::2%en0]:29528"},
		{"[fe80::2%en0]:3000", "[fe80::2%en0]:3000"},
		{"", ""}, {"host:", ""}, {"host:abc", ""}, {"host:0", ""}, {"host:65536", ""},
		{"::not:an:ip", ""}, {"host/path", ""}, {"host name", ""}, {"http://localhost:9528", ""},
		{"[::1", ""}, {"[invalid]:10", ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, err := normalizeAddress(tc.input, "29528")
			if tc.expected == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.expected, got)
		})
	}
}

func TestNodeConfigInvalid(t *testing.T) {
	for _, test := range []string{"stray", "--unknown", "--refresh=0", "--rpctimeout=-2s", "--devnet-action-timeout=0", "--lab-action-timeout=0", "--lab-log-tail-lines=-1", "--devnet-nodes=1", "--devnet-nodes=6", "--listen=127.0.0.1:65536", "--rpcserver=host:0"} {
		t.Run(test, func(t *testing.T) {
			_, err := loadConfig([]string{test})
			require.Error(t, err)
		})
	}
	for _, args := range [][]string{{"--devnet", "--testnet-lab"}, {"--obtcmainnet", "--obtctestnet"}, {"--obtcregtest", "--obtcmainnet72h"}, {"--", "extra"}} {
		_, err := loadConfig(args)
		require.Error(t, err)
	}
}

func TestNodeConfigNetworks(t *testing.T) {
	for _, tc := range []struct{ flag, name, port string }{
		{"", "obtcmainnet", "9528"},
		{"--obtcmainnet", "obtcmainnet", "9528"},
		{"--obtcmainnet72h", "obtcmainnet72h", "39528"},
		{"--obtctestnet", "obtctestnet", "19528"},
		{"--obtcregtest", "obtcregtest", "29528"},
		{"--devnet", "obtcregtest", "29528"},
		{"--testnet-lab", "obtctestnet", "19528"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			args := []string{"--listen=127.0.0.1:0", "--refresh=2s", "--rpctimeout=10s"}
			if tc.flag != "" {
				args = append(args, tc.flag)
			}
			cfg, err := loadConfig(args)
			require.NoError(t, err)
			require.Equal(t, tc.name, cfg.NetworkName)
			require.Equal(t, "127.0.0.1:"+tc.port, cfg.RPCServer)
			require.Equal(t, 2*time.Second, cfg.Refresh)
			require.Equal(t, 10*time.Second, cfg.RPCTimeout)
			require.Equal(t, tc.flag == "--devnet", cfg.NoTLS)
		})
	}
}

func TestNodeConfigPaths(t *testing.T) {
	t.Setenv("NODE_TEMP_DATA", t.TempDir())
	cfg, err := loadConfig([]string{"--rpccert=$NODE_TEMP_DATA/temp/../rpc.cert", "--devnet-manifest=~/data/manifest.json"})
	require.NoError(t, err)
	require.Equal(t, filepath.Join(os.Getenv("NODE_TEMP_DATA"), "rpc.cert"), cfg.RPCCert)
	require.Equal(t, filepath.Join(filepath.Dir(btcdHomeDir), "data", "manifest.json"), cfg.DevnetManifest)
	cfg, err = loadConfig([]string{"--rpccert="})
	require.NoError(t, err)
	require.Empty(t, cfg.RPCCert)
}
