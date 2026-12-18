// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestCheckpointCommand(t *testing.T) {
	home := checkpointConfig(t)
	args := []string{"findcheckpoint", "--datadir=" + home, "--regtest"}
	os.Args = []string{"findcheckpoint", "--help"}
	require.NoError(t, realMain())
	os.Args = []string{"findcheckpoint", "--numcandidates=0"}
	require.Error(t, realMain())
	os.Args = args
	require.ErrorContains(t, realMain(), "failed to load database")
	require.NoDirExists(t, cfg.DataDir)

	// The testnet database is at genesis. Its last configured checkpoint
	// must still affect the minimum height reported by the command.
	p := &chaincfg.TestNet3Params
	dir := filepath.Join(home, netName(p))
	require.NoError(t, os.MkdirAll(dir, 0700))
	dbName := blockDbNamePrefix + "_" + defaultDbType
	db, err := database.Create(defaultDbType, filepath.Join(dir, dbName), p.Net)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	os.Args = []string{"findcheckpoint", "--datadir=" + home, "--testnet"}
	require.NotEmpty(t, p.Checkpoints)
	last := p.Checkpoints[len(p.Checkpoints)-1]
	require.ErrorContains(t, realMain(), fmt.Sprintf("checkpoint height %d ", last.Height))

	os.Args = args
	cfg, _, err = loadConfig()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(cfg.DataDir, 0700))
	path := filepath.Join(cfg.DataDir, dbName)
	db, err = database.Create(defaultDbType, path, activeNetParams.Net)
	require.NoError(t, err)
	extend := func(db database.DB, height int32) {
		t.Helper()
		defer func() { require.NoError(t, db.Close()) }()
		chain, err := blockchain.New(&blockchain.Config{DB: db, ChainParams: activeNetParams,
			TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20})
		require.NoError(t, err)
		extendCheckpointChain(t, chain, height)
		require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))
	}
	extend(db, blockchain.CheckpointConfirmations)
	run := func() { require.NoError(t, realMain()) }
	os.Args = append(args, "--gooutput")
	require.Empty(t, captureCheckpointOutput(t, run))
	os.Args = args
	require.Contains(t, captureCheckpointOutput(t, run), "No candidates found")

	db, err = database.Open(defaultDbType, path, activeNetParams.Net)
	require.NoError(t, err)
	extend(db, blockchain.CheckpointConfirmations+5)
	os.Args = append(args, "--numcandidates=1")
	out := captureCheckpointOutput(t, run)
	require.Contains(t, out, "Candidate 1 -- Height: 5")
	require.NotContains(t, out, "Candidate 2")
	os.Args = append(args, "--gooutput", "-n2")
	out = captureCheckpointOutput(t, run)
	checkGoSyntax(t, out)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 2)
	require.True(t, strings.HasPrefix(lines[0], "{5, newHashFromStr("))
	require.True(t, strings.HasPrefix(lines[1], "{3, newHashFromStr("))

	closed, err := os.CreateTemp(home, "closed")
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	old := os.Stdout
	defer func() { os.Stdout = old }()
	os.Stdout = closed
	require.ErrorContains(t, realMain(), "failed to print candidate")
}
