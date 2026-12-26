// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

func TestNormalizeAddressOBTCDefaultPorts(t *testing.T) {
	tests := []struct {
		name      string
		addr      string
		chain     *chaincfg.Params
		useWallet bool
		want      string
	}{
		{
			name:  "obtc mainnet node rpc",
			addr:  "127.0.0.1",
			chain: &chaincfg.ObtcMainNetParams,
			want:  "127.0.0.1:9528",
		},
		{
			name:  "obtc mainnet 72h rehearsal node rpc",
			addr:  "127.0.0.1",
			chain: &chaincfg.ObtcMainNet72hParams,
			want:  "127.0.0.1:39528",
		},
		{
			name:  "obtc testnet node rpc",
			addr:  "127.0.0.1",
			chain: &chaincfg.ObtcTestNetParams,
			want:  "127.0.0.1:19528",
		},
		{
			name:  "obtc regtest node rpc",
			addr:  "127.0.0.1",
			chain: &chaincfg.ObtcRegTestParams,
			want:  "127.0.0.1:29528",
		},
		{
			name:      "obtc mainnet wallet rpc",
			addr:      "127.0.0.1",
			chain:     &chaincfg.ObtcMainNetParams,
			useWallet: true,
			want:      "127.0.0.1:9554",
		},
		{
			name:      "obtc mainnet 72h rehearsal wallet rpc",
			addr:      "127.0.0.1",
			chain:     &chaincfg.ObtcMainNet72hParams,
			useWallet: true,
			want:      "127.0.0.1:39554",
		},
		{
			name:      "obtc testnet wallet rpc",
			addr:      "127.0.0.1",
			chain:     &chaincfg.ObtcTestNetParams,
			useWallet: true,
			want:      "127.0.0.1:19554",
		},
		{
			name:      "obtc regtest wallet rpc",
			addr:      "127.0.0.1",
			chain:     &chaincfg.ObtcRegTestParams,
			useWallet: true,
			want:      "127.0.0.1:29554",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeAddress(tc.addr, tc.chain, tc.useWallet)
			if err != nil {
				t.Fatalf("normalizeAddress returned error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("normalizeAddress() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRPCServerEndpoints(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"localhost", "localhost:29528"},
		{"host:12345", "host:12345"},
		{"::1", "[::1]:29528"},
		{"[::1]", "[::1]:29528"},
		{"[::1]:12345", "[::1]:12345"},
		{"[fe80::1%en0]", "[fe80::1%en0]:29528"},
		{"localhost/wallet/test", "localhost:29528/wallet/test"},
		{"host:12345/wallet/test", "host:12345/wallet/test"},
		{"[::1]/rpc", "[::1]:29528/rpc"},
		{"[fe80::1%en0]/rpc", "[fe80::1%en0]:29528/rpc"},
		{"[::1]:12345/path%2Fname/", "[::1]:12345/path%2Fname/"},
		{"localhost:/rpc", ""},
		{"[::1]:/rpc", ""},
		{"host:", ""},
		{"[::1]:", ""},
		{"[invalid]", ""},
		{"[::1", ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, err := normalizeAddress(tc.input, &chaincfg.ObtcRegTestParams, false)
			if tc.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestNetworkConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "btcctl.conf")
	t.Setenv("BTCCTL_TEST_DIR", dir)
	require.NoError(t, os.WriteFile(path, []byte("rpcserver=localhost\nrpccert=$BTCCTL_TEST_DIR/ca.cert\n"), 0600))
	for _, tc := range []struct {
		name  string
		flags []string
		want  string
	}{
		{"main", nil, "localhost:8334"},
		{"test3", []string{"--testnet"}, "localhost:18334"},
		{"test4", []string{"--testnet4"}, "localhost:48334"},
		{"simulation", []string{"--simnet"}, "localhost:18556"},
		{"regression", []string{"--regtest"}, "localhost:18334"},
		{"signet", []string{"--signet"}, "localhost:38334"},
		{"obtc main", []string{"--obtcmainnet"}, "localhost:9528"},
		{"rehearsal", []string{"--obtcmainnet72h"}, "localhost:39528"},
		{"obtc test wallet", []string{"--obtctestnet", "--wallet"}, "localhost:19554"},
		{"override", []string{"--obtcregtest", "--rpcserver=[::1]"}, "[::1]:29528"},
		{"wallet path", []string{"--obtcregtest", "--wallet", "--rpcserver=localhost/wallet/test"}, "localhost:29554/wallet/test"},
		{"conflicting networks", []string{"--obtcregtest", "--testnet"}, ""},
		{"unavailable wallet", []string{"--regtest", "--wallet"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := append([]string{"--configfile=" + path}, tc.flags...)
			cfg, args, err := loadConfig(append(flags, "getblockhash", "1"), io.Discard, io.Discard)
			if tc.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{"getblockhash", "1"}, args)
			require.Equal(t, tc.want, cfg.RPCServer)
			require.Equal(t, filepath.Join(dir, "ca.cert"), cfg.RPCCert)
		})
	}
}

func TestInformationalCommands(t *testing.T) {
	path := filepath.Join(t.TempDir(), "no-config")
	for _, flag := range []string{"-h", "--help", "-V", "--version", "-l", "--listcommands"} {
		t.Run(flag, func(t *testing.T) {
			var out, diagnostics bytes.Buffer
			status := run([]string{"--configfile=" + path, flag}, nil, &out, &diagnostics)
			require.Zero(t, status)
			require.Empty(t, diagnostics.String())
			require.NoFileExists(t, path)
			text := out.String()
			switch flag {
			case "-h", "--help":
				require.Equal(t, 1, strings.Count(text, "Usage:"))
				// go-flags accepts both forms on Windows and prints
				// the native slash prefix in its usage text.
				option := "--obtcregtest"
				if runtime.GOOS == "windows" {
					option = "/obtcregtest"
				}
				require.Contains(t, text, option)
				require.Contains(t, text, "standard input")
			case "-V", "--version":
				require.Contains(t, text, "version "+version())
			default:
				chain, wallet, found := strings.Cut(text, "Wallet Server Commands (--wallet):")
				require.True(t, found)
				require.Contains(t, chain, "getblockhash")
				require.Contains(t, wallet, "getbalance")
				require.NotContains(t, chain, "getbalance")
				require.NotContains(t, text, "notifyblocks")
			}
		})
	}
}

func TestExplicitConfigReadFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.conf")
	require.NoError(t, os.WriteFile(path, []byte("unknown-option=yes\n"), 0600))
	missing := filepath.Join(dir, "missing.conf")
	for _, tc := range []struct {
		name, path, want string
	}{
		{"directory", dir, "is a directory"},
		{"missing", missing, missing},
		{"parent file", filepath.Join(path, "child"), "child"},
		{"unknown setting", path, "unknown-option"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, diagnostics bytes.Buffer
			code := run([]string{"-C", tc.path, "getblockcount"}, nil, &out, &diagnostics)
			require.Equal(t, 1, code)
			require.Empty(t, out.String())
			require.Contains(t, diagnostics.String(), tc.want)
			require.Equal(t, 1, strings.Count(diagnostics.String(), "Failed to load config"))
			require.NoFileExists(t, missing)
		})
	}
}

func TestConfigPathAndOverrides(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BTCCTL_TEST_DIR", dir)
	original := btcctlHomeDir
	btcctlHomeDir = filepath.Join(dir, "cli")
	t.Cleanup(func() { btcctlHomeDir = original })
	path := filepath.Join(dir, "node.conf")
	require.NoError(t, os.WriteFile(path, []byte("obtcregtest=1\nrpcserver=localhost\n"), 0600))
	for _, name := range []string{"~/node.conf", "$BTCCTL_TEST_DIR/node.conf"} {
		c, args, err := loadConfig([]string{"--configfile=" + name, "--rpcserver=[::1]", "getblockcount"},
			io.Discard, io.Discard)
		require.NoError(t, err)
		require.Equal(t, path, c.ConfigFile)
		require.Equal(t, "[::1]:29528", c.RPCServer)
		require.Equal(t, []string{"getblockcount"}, args)
	}
	var out, diagnostics bytes.Buffer
	require.Equal(t, 1, run([]string{"-C", path, "--bad-option"}, nil, &out, &diagnostics))
	require.Empty(t, out.String())
	require.Contains(t, diagnostics.String(), "bad-option")
}

func TestInformationalOutputFailure(t *testing.T) {
	for _, flag := range []string{"-h", "-l", "-V"} {
		var diagnostics bytes.Buffer
		code := run([]string{flag}, nil, failedOutput{}, &diagnostics)
		require.Equal(t, 1, code)
		require.Contains(t, diagnostics.String(), io.ErrClosedPipe.Error())
		require.NotContains(t, diagnostics.String(), "load config")
	}
	var out, diagnostics bytes.Buffer
	path := filepath.Join(t.TempDir(), "missing")
	code := run([]string{"--unknown-option", "-C", path, "--version"}, nil, &out, &diagnostics)
	require.Equal(t, 1, code)
	require.Contains(t, diagnostics.String(), "unknown-option")
	require.Empty(t, out.String())
	require.NoFileExists(t, path)
}

func TestRunConfiguredNode(t *testing.T) {
	node, requests := rpcFixture(t, 200, `{"id":1,"result":"block-at-seven"}`)
	path := filepath.Join(t.TempDir(), "client.conf")
	require.NoError(t, os.WriteFile(path, []byte("obtcregtest=1\nnotls=1\nrpcserver=localhost\n"), 0600))
	var out, diagnostics bytes.Buffer
	code := run([]string{"-C", path, "--rpcserver=" + node.RPCServer, "getblockhash", "-"},
		strings.NewReader("7\n"), &out, &diagnostics)
	require.Zero(t, code, diagnostics.String())
	require.Empty(t, diagnostics.String())
	require.Equal(t, "block-at-seven\n", out.String())
	require.Len(t, requests, 1)
	require.JSONEq(t, `{"jsonrpc":"1.0","id":1,"method":"getblockhash","params":[7]}`, <-requests)
}

func TestClientConfigPublication(t *testing.T) {
	dir := t.TempDir()
	server := filepath.Join(dir, "server.conf")
	dst := filepath.Join(dir, "cli", "btcctl.conf")
	require.ErrorIs(t, createDefaultConfigFile(dst, server), os.ErrNotExist)
	require.NoFileExists(t, dst)
	require.Error(t, createDefaultConfigFile(dst, dir))
	require.NoFileExists(t, dst)
	for _, input := range []string{"", "rpcuser=example\n", "rpcpass=example\n"} {
		require.NoError(t, os.WriteFile(server, []byte(input), 0600))
		require.NoError(t, createDefaultConfigFile(dst, server))
		require.NoFileExists(t, dst)
	}

	const settings = "rpcuser=example\nrpcpass=fixture\nnotls=1\n"
	require.NoError(t, os.WriteFile(server, []byte(settings+"maxpeers=3\n"), 0600))
	require.NoError(t, createDefaultConfigFile(dst, server))
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, settings, string(got))

	// A second startup that already checked for a missing file cannot
	// overwrite the completed file or discard later operator changes.
	other := []byte("rpcserver=localhost\n")
	require.NoError(t, os.WriteFile(dst, other, 0600))
	require.ErrorIs(t, createDefaultConfigFile(dst, server), os.ErrExist)
	got, err = os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, other, got)
}
