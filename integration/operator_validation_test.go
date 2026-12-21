//go:build rpctest
// +build rpctest

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package integration

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/stretchr/testify/require"
)

// Build the single-file commands as documented for use from the node root.
func buildValidationTool(t *testing.T, name, source string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	cmd := exec.Command("go", "build", "-mod=readonly", "-o", path, "./scripts/validation/"+source)
	cmd.Dir = repoRootFromIntegration(t)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return path
}

func validationNode(t *testing.T) (*rpctest.Harness, []string) {
	t.Helper()
	h, err := rpctest.New(&chaincfg.ObtcRegTestParams, nil, []string{"--expiryindex"}, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.TearDown()) })
	require.NoError(t, h.SetUp(true, 44))
	conn := h.RPCConfig()
	cert := filepath.Join(t.TempDir(), "rpc.cert")
	require.NoError(t, os.WriteFile(cert, conn.Certificates, 0600))
	return h, []string{"-rpchost=" + conn.Host, "-rpcuser=" + conn.User, "-rpcpass=" + conn.Pass, "-rpccert=" + cert}
}

func TestExpiryValidatorCLI(t *testing.T) {
	tool := buildValidationTool(t, "validator", "utxo_expiry_validator.go")
	_, args := validationNode(t)
	report := filepath.Join(t.TempDir(), "validation.json")
	out := runCLI(t, tool, append(args, "-start=145", "-end=288", "-max=3", "-output="+report)...)
	require.Contains(t, out, "completed successfully")
	var parsed struct {
		Summary struct {
			Tests   int    `json:"total_tests"`
			Passed  int    `json:"passed"`
			Network string `json:"network"`
		} `json:"validation_summary"`
		Results []struct {
			Name    string         `json:"test_name"`
			Details map[string]any `json:"details"`
		} `json:"test_results"`
	}
	data, err := os.ReadFile(report)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &parsed))
	require.Equal(t, "obtcregtest", parsed.Summary.Network)
	require.Equal(t, 6, parsed.Summary.Tests)
	require.Equal(t, 6, parsed.Summary.Passed)

	// A full first page and a real second page exercise both the
	// optional outpoint parameter and the returned cursor format.
	byName := make(map[string]map[string]any)
	for _, result := range parsed.Results {
		byName[result.Name] = result.Details
	}
	require.EqualValues(t, 144, byName["index_availability"]["tip_height"])
	require.EqualValues(t, 3, byName["basic_query"]["total_results"])
	require.EqualValues(t, 1, byName["pagination"]["total_results"])
	require.EqualValues(t, 3, byName["pagination"]["next_total_results"])
	require.EqualValues(t, 0, byName["edge_cases"]["future_results"])
}

func TestReplayAuditCLI(t *testing.T) {
	tool := buildValidationTool(t, "audit", "replay_block_audit/main.go")
	h, rpc := validationNode(t)
	blocks, err := h.Client.Generate(2)
	require.NoError(t, err)
	dir := t.TempDir()
	cache := "-block-cache-dir=" + filepath.Join(dir, "blocks")
	state := filepath.Join(dir, "pause.json")
	checkpoint := "-checkpoint=" + state
	opts := []string{cache, "-start=144", "-json", "-check-reap-selection"}

	online := runCLI(t, tool, append(rpc, opts...)...)
	var parsed struct {
		Summary struct {
			Blocks   int `json:"audited_blocks"`
			Reap     int `json:"reap_blocks"`
			Problems int `json:"issue_count"`
			Top      int `json:"tip_height"`
		} `json:"summary"`
	}
	require.NoError(t, json.Unmarshal([]byte(online), &parsed))
	require.Equal(t, 146, parsed.Summary.Top)
	require.Equal(t, 3, parsed.Summary.Blocks)
	require.Equal(t, 2, parsed.Summary.Reap)
	require.Zero(t, parsed.Summary.Problems)
	// Replay up to the last block before the first REAP spend, then
	// restore into a new process with no RPC configuration.
	offline := append(opts, "-offline")
	runCLI(t, tool, append(offline, checkpoint, "-end=144")...)
	resumed := runCLI(t, tool, append(offline, checkpoint, "-resume")...)
	require.JSONEq(t, online, resumed)
	fromScratch := runCLI(t, tool, offline...)
	require.JSONEq(t, online, fromScratch)

	// A completed checkpoint now includes removals as well as additions.
	// Disconnect the last block and ensure that an online retry fails
	// without replacing the state. Reconsideration must permit reuse.
	require.Len(t, blocks, 2)
	before, err := os.ReadFile(state)
	require.NoError(t, err)
	require.NoError(t, h.Client.InvalidateBlock(blocks[1]))
	resumeOnline := append(append(rpc, opts...), checkpoint, "-resume")
	out, err := exec.Command(tool, resumeOnline...).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(out), "checkpoint")
	after, err := os.ReadFile(state)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.NoError(t, h.Client.ReconsiderBlock(blocks[1]))
	require.JSONEq(t, online, runCLI(t, tool, resumeOnline...))

	// Extend after resuming from the post-spend state. Compare every
	// field to an independent pass through the expanded cache.
	_, err = h.Client.Generate(1)
	require.NoError(t, err)
	extended := runCLI(t, tool, resumeOnline...)
	require.JSONEq(t, extended, runCLI(t, tool, offline...))
	require.NoError(t, json.Unmarshal([]byte(extended), &parsed))
	require.Equal(t, 147, parsed.Summary.Top)
	require.Equal(t, 4, parsed.Summary.Blocks)
	require.Equal(t, 3, parsed.Summary.Reap)
}
