// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btclog"
	"github.com/stretchr/testify/require"
)

func addBlockTestConfig(t *testing.T) *bytes.Buffer {
	t.Helper()
	oldArgs, oldCfg, oldLog, oldParams := os.Args, cfg, log, activeNetParams
	t.Cleanup(func() {
		os.Args, cfg, log, activeNetParams = oldArgs, oldCfg, oldLog, oldParams
	})
	cfg = &config{DataDir: t.TempDir(), DbType: defaultDbType, Progress: defaultProgress}
	activeNetParams = &chaincfg.RegressionNetParams
	buf := new(bytes.Buffer)
	log = btclog.NewBackend(buf).Logger("IMPORT")
	return buf
}

func TestImportOptions(t *testing.T) {
	addBlockTestConfig(t)
	home := cfg.DataDir
	file := filepath.Join(home, defaultDataFile)
	require.NoError(t, os.WriteFile(file, nil, 0600))
	for _, tc := range []struct {
		name, flag, dir string
		params          *chaincfg.Params
	}{
		{"regtest", "--regtest", "regtest", &chaincfg.RegressionNetParams},
		{"testnet3", "--testnet", "testnet", &chaincfg.TestNet3Params},
		{"testnet4", "--testnet4", "testnet4", &chaincfg.TestNet4Params},
		{"simulation", "--simnet", "simnet", &chaincfg.SimNetParams},
		{"default-after-other-networks", "", "mainnet", &chaincfg.MainNetParams},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.Args = []string{"addblock", "--datadir=" + home, "--infile=" + file, "--addrindex"}
			if tc.flag != "" {
				os.Args = append(os.Args, tc.flag)
			}
			got, rest, err := loadConfig()
			require.NoError(t, err)
			require.Empty(t, rest)
			require.Same(t, tc.params, activeNetParams)
			require.Equal(t, filepath.Join(home, tc.dir), got.DataDir)
			require.Equal(t, defaultProgress, got.Progress)
			require.True(t, got.AddrIndex)
			require.Equal(t, defaultDbType, got.DbType)
		})
	}
}

func TestInvalidImportOptions(t *testing.T) {
	addBlockTestConfig(t)
	home := cfg.DataDir
	file := filepath.Join(home, defaultDataFile)
	require.NoError(t, os.WriteFile(file, nil, 0600))
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"conflict", []string{"--testnet4", "--simnet"}},
		{"unsupported-db", []string{"--dbtype=missing"}},
		{"negative-progress", []string{"--progress=-1"}},
		{"missing", []string{"--infile=" + file + ".missing"}},
		{"directory", []string{"--infile=" + home}},
		{"invalid-flag", []string{"--no-such-option"}},
		{"invalid-number", []string{"--progress=abc"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := activeNetParams
			os.Args = append([]string{"addblock", "--datadir=" + home, "--infile=" + file}, tc.args...)
			_, _, err := loadConfig()
			require.Error(t, err)
			require.Same(t, prev, activeNetParams)
		})
	}
	if strconv.IntSize == 64 {
		os.Args = []string{"addblock", "--infile=" + file, "--progress=9223372037"}
		_, _, err := loadConfig()
		require.Error(t, err)
	}
}

func TestImportProgress(t *testing.T) {
	for _, tc := range []struct {
		name       string
		interval   int
		elapsed    time.Duration
		count, txs int64
		want       string
	}{
		{"disabled", 0, time.Hour, 0, 1, ""},
		{"too-soon", 60, time.Second, 1, 1, ""},
		{"singular", 1, 2 * time.Second, 0, 1, "Processed 1 block in"},
		{"plural", 1, 2 * time.Second, 2, 5, "Processed 3 blocks in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := addBlockTestConfig(t)
			cfg.Progress = tc.interval
			start := time.Now().Add(-tc.elapsed)
			bi := blockImporter{lastLogTime: start, receivedLogBlocks: tc.count,
				receivedLogTx: tc.txs, lastHeight: 7}
			bi.logProgress()
			if tc.want == "" {
				require.Empty(t, buf.String())
				require.Equal(t, start, bi.lastLogTime)
				return
			}
			require.Contains(t, buf.String(), tc.want)
			require.Contains(t, buf.String(), "height 7")
			if tc.txs == 1 {
				require.Contains(t, buf.String(), "1 transaction,")
			} else {
				require.Contains(t, buf.String(), "5 transactions,")
			}
			require.Zero(t, bi.receivedLogBlocks)
			require.Zero(t, bi.receivedLogTx)
			require.True(t, bi.lastLogTime.After(start))
		})
	}
}
