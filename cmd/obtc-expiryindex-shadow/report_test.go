// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestShadowPreflight(t *testing.T) {
	args := []string{"--dbnet=regtest", "--source-dbpath=x", "--index-dbpath=y", "--fork-height=0", "--fork-hash=" + chaincfg.RegressionNetParams.GenesisHash.String()}
	for _, flag := range []string{"extra", "--batch-size=0", "--progress-every=-1", "--list-limit=0", "--reap-limit=0", "--unknown", "--fork-height=-1", "--index-dbpath=", "--source-dbpath="} {
		t.Run(flag, func(t *testing.T) {
			_, err := parseConfig(io.Discard, append(args, flag))
			require.Error(t, err)
		})
	}
	cfg := shadowFixture(t, nil)
	for name, change := range map[string]func(*config){
		"missing source":        func(c *config) { c.SourceDBPath += ".other" },
		"unknown dbnet":         func(c *config) { c.DBNet = "other" },
		"bad hash":              func(c *config) { c.ForkHash = "invalid" },
		"wrong hash":            func(c *config) { c.ForkHash = strings.Repeat("0", 64) },
		"missing mapping":       func(c *config) { c.ForkHeight = 1 },
		"missing report parent": func(c *config) { c.OutPath = filepath.Join(filepath.Dir(cfg.IndexDBPath), "missing", "out.json") },
	} {
		t.Run(name, func(t *testing.T) {
			local := *cfg
			local.IndexDBPath = filepath.Join(filepath.Dir(cfg.IndexDBPath), name)
			change(&local)
			_, err := run(io.Discard, &local)
			require.Error(t, err)
			_, err = os.Stat(local.IndexDBPath)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestShadowSizeAfterClose(t *testing.T) {
	cfg := shadowFixture(t, nil)
	cfg.BenchmarkHeight = 1
	r, err := run(io.Discard, cfg)
	require.NoError(t, err)
	size, err := dirSize(cfg.IndexDBPath)
	require.NoError(t, err)
	require.Positive(t, size)
	require.Equal(t, size, r.IndexDBBytes)
	require.Len(t, r.QueryBenchmarks, 2)
	require.EqualValues(t, 1, r.QueryBenchmarks[0].Height)
	require.Zero(t, rate(1, 0))
	require.Equal(t, 2.0, rate(1, time.Second/2))
}

func TestShadowQueryLimits(t *testing.T) {
	params := &chaincfg.ObtcMainNetParams
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "index"), wire.TestNet)
	require.NoError(t, err)
	defer db.Close()
	_, err = expiryindex.BuildShadowIndexFromUTXO(db, params, func(visit func(expiryindex.ShadowUTXO) error) error {
		for i := range 5 {
			if err := visit(expiryindex.ShadowUTXO{
				OutPoint:     wire.OutPoint{Hash: chainhash.Hash{byte(i + 1)}},
				CreateHeight: 1, Amount: int64(i + 1),
			}); err != nil {
				return err
			}
		}
		return nil
	}, expiryindex.ShadowBuildOptions{ChainTipHeight: 1, ChainTipHash: &chainhash.Hash{1}, BatchSize: 2})
	require.NoError(t, err)
	idx, err := expiryindex.NewExpiryIndex(db, params)
	require.NoError(t, err)
	height := int32(chaincfg.GetExpiryParams(params).WindowBlocks) + 1
	for _, limits := range [][2]int{{1, 2}, {2, 2}, {4, 1}, {5, 1}, {5, 5}, {6, 5}, {5, 6}, {math.MaxInt, math.MaxInt}} {
		t.Run(fmt.Sprint(limits), func(t *testing.T) {
			queries, err := runBenchmarks(idx, height, limits[0], limits[1])
			require.NoError(t, err)
			require.Len(t, queries, 2)
			for i, query := range queries {
				require.Equal(t, limits[i], query.Limit)
				require.Equal(t, min(5, limits[i]), query.Results)
				require.Equal(t, limits[i] < 5, query.HasMore, query.Name)
			}
		})
	}
	before, err := runBenchmarks(idx, height-1, 1, 1)
	require.NoError(t, err)
	for _, q := range before {
		require.Zero(t, q.Results)
		require.False(t, q.HasMore)
	}
}

func TestShadowCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	require.Zero(t, command([]string{"--help"}, &stdout, &stderr))
	require.Contains(t, stderr.String(), "Usage of obtc-expiryindex-shadow")
	require.Empty(t, stdout.String())
	stderr.Reset()
	require.Equal(t, 2, command(nil, &stdout, &stderr))
	require.Contains(t, stderr.String(), "configuration error")
	cfg := shadowFixture(t, nil)
	reportPath := filepath.Join(filepath.Dir(cfg.IndexDBPath), "report.json")
	args := []string{"--dbnet=regtest", "--source-dbpath=" + cfg.SourceDBPath, "--index-dbpath=" + cfg.IndexDBPath,
		"--fork-height=0", "--fork-hash=" + cfg.ForkHash, "--out=" + reportPath}
	stderr.Reset()
	require.Equal(t, 0, command(args, &stdout, &stderr), stderr.String())
	data, err := os.ReadFile(reportPath)
	require.NoError(t, err)
	require.Equal(t, data, stdout.Bytes())
	var r result
	require.NoError(t, json.Unmarshal(data, &r))
	require.Equal(t, cfg.ForkHash, r.ForkHash)
	require.Positive(t, r.IndexDBBytes)
	stdout.Reset()
	stderr.Reset()
	require.Equal(t, 1, command(args, &stdout, &stderr))
	require.Empty(t, stdout.String())
	require.Contains(t, stderr.String(), "--reset-index")
	current, err := os.ReadFile(reportPath)
	require.NoError(t, err)
	require.Equal(t, data, current)
	require.Equal(t, 0, command(append(args, "--reset-index"), &stdout, &stderr))
	require.True(t, json.Valid(stdout.Bytes()))
}
