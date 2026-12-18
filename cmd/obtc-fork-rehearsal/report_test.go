// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func forkFixture(t *testing.T) *config {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "source")
	p := &chaincfg.RegressionNetParams
	db, err := database.Create("ffldb", path, p.Net)
	require.NoError(t, err)
	_, err = blockchain.New(&blockchain.Config{DB: db, ChainParams: p, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
	require.NoError(t, db.Close())
	require.NoError(t, err)
	cfg, err := parseConfig([]string{"--network=obtcmainnet", "--dbnet=regtest", "--dbpath=" + path,
		"--fork-height=0", "--fork-hash=" + p.GenesisHash.String(), "--out=" + filepath.Join(dir, "report.json")})
	require.NoError(t, err)
	return cfg
}

func TestRehearsalKeepsReportOutsideSource(t *testing.T) {
	cfg := forkFixture(t)
	base := filepath.Dir(cfg.DBPath)
	for _, path := range []string{
		cfg.DBPath,
		filepath.Join(cfg.DBPath, "report.json"),
		filepath.Join(cfg.DBPath, "metadata", "test.json"),
		base,
		filepath.Join(base, "missing", "test.json"),
	} {
		cfg.OutPath = path
		if _, err := run(cfg); err == nil {
			t.Errorf("accepted report destination %s", path)
		}
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(cfg.DBPath, alias); err != nil {
		if errors.Is(err, os.ErrPermission) {
			t.Skip("symlinks unavailable")
		}
		t.Fatal(err)
	}
	cfg.OutPath = filepath.Join(alias, "report.json")
	_, err := run(cfg)
	require.Error(t, err)
	cfg.OutPath = filepath.Join(base, "report.json")
	require.NoError(t, os.Symlink(filepath.Join(base, "unrelated"), cfg.OutPath))
	_, err = run(cfg)
	require.Error(t, err)
	cfg.OutPath = ""
	_, err = run(cfg)
	require.NoError(t, err)
}

func TestRehearsalCLI(t *testing.T) {
	var stdout, stderr bytes.Buffer
	require.Equal(t, 0, command([]string{"--help"}, &stdout, &stderr))
	require.Empty(t, stdout.String())
	require.Equal(t, 2, command(nil, &stdout, &stderr))
	require.Contains(t, stderr.String(), "configuration error")
	cfg := forkFixture(t)
	args := []string{"--network=obtcmainnet", "--dbnet=regtest", "--fork-height=0", "--fork-hash=" + cfg.ForkHash, "--dbpath=" + cfg.DBPath}
	stderr.Reset()
	require.Equal(t, 1, command(append(args, "--out="+filepath.Join(cfg.DBPath, "report")), &stdout, &stderr))
	require.Contains(t, stderr.String(), "report path")
	require.Empty(t, stdout.String())
	stderr.Reset()
	require.Zero(t, command(append(args, "--out="+cfg.OutPath), &stdout, &stderr))
	data, err := os.ReadFile(cfg.OutPath)
	require.NoError(t, err)
	require.Empty(t, stderr.String())
	require.Equal(t, data, stdout.Bytes())
	var report result
	require.NoError(t, json.Unmarshal(data, &report))
	require.EqualValues(t, 32, report.SimulationTipHeight)
	require.True(t, report.BTCNextRejected)
}
