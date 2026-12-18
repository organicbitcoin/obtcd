// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

func TestCheckpointOptions(t *testing.T) {
	home := checkpointConfig(t)
	for _, tc := range []struct {
		name, flag, dir string
		params          *chaincfg.Params
	}{
		{"regression", "--regtest", "regtest", &chaincfg.RegressionNetParams},
		{"testnet3", "--testnet", "testnet", &chaincfg.TestNet3Params},
		{"testnet4", "--testnet4", "testnet4", &chaincfg.TestNet4Params},
		{"simulation", "--simnet", "simnet", &chaincfg.SimNetParams},
		{"default-after-other-networks", "", "mainnet", &chaincfg.MainNetParams},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.Args = []string{"findcheckpoint", "--datadir=" + home}
			if tc.flag != "" {
				os.Args = append(os.Args, tc.flag)
			}
			got, rest, err := loadConfig()
			require.NoError(t, err)
			require.Empty(t, rest)
			require.Same(t, tc.params, activeNetParams)
			require.Equal(t, filepath.Join(home, tc.dir), got.DataDir)
			require.Equal(t, defaultNumCandidates, got.NumCandidates)
			require.Equal(t, defaultDbType, got.DbType)
			require.False(t, got.UseGoOutput)
		})
	}
	for _, n := range []int{1, 20} {
		os.Args = []string{"findcheckpoint", "-g", fmt.Sprintf("--numcandidates=%d", n)}
		got, _, err := loadConfig()
		require.NoError(t, err)
		require.Equal(t, n, got.NumCandidates)
		require.True(t, got.UseGoOutput)
	}
}

func TestInvalidCheckpointOptions(t *testing.T) {
	checkpointConfig(t)
	for _, arg := range []string{"--simnet", "--testnet", "--regtest", "--dbtype=missing", "--numcandidates=0", "-n21", "--numcandidates=not-a-number", "--unknown"} {
		t.Run(arg, func(t *testing.T) {
			activeNetParams = &chaincfg.MainNetParams
			os.Args = []string{"findcheckpoint", "--testnet4", arg}
			_, _, err := loadConfig()
			require.Error(t, err)
			require.Same(t, &chaincfg.MainNetParams, activeNetParams)
		})
	}
}

func captureCheckpointOutput(t *testing.T, run func()) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "output")
	require.NoError(t, err)
	old := os.Stdout
	os.Stdout = f
	defer func() { os.Stdout = old; f.Close() }()
	run()
	data, err := os.ReadFile(f.Name())
	require.NoError(t, err)
	return string(data)
}

func TestCheckpointOutput(t *testing.T) {
	checkpointConfig(t)
	cp := &chaincfg.Checkpoint{Height: 42, Hash: activeNetParams.GenesisHash}
	display := func() { require.NoError(t, showCandidate(3, cp)) }
	require.Equal(t, fmt.Sprintf("Candidate 3 -- Height: 42, Hash: %v\n", cp.Hash), captureCheckpointOutput(t, display))
	cfg.UseGoOutput = true
	out := captureCheckpointOutput(t, display)
	require.Equal(t, fmt.Sprintf("{42, newHashFromStr(\"%v\")},\n", cp.Hash), out)
	checkGoSyntax(t, out)
}

func checkGoSyntax(t *testing.T, output string) {
	t.Helper()
	source := "package chaincfg\nvar _ = []Checkpoint{\n" + output + "}\n"
	_, err := parser.ParseFile(token.NewFileSet(), "candidates.go", source, 0)
	require.NoError(t, err)
}
