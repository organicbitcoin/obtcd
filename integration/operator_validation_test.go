//go:build rpctest
// +build rpctest

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package integration

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/stretchr/testify/require"
)

// Build a fresh executable per test so -count can reuse the process after
// cleanup of the previous test directory.
func buildValidationTool(t *testing.T, name, source string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	cmd := exec.Command("go", "build", "-mod=readonly", "-o", path, source)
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
	tool := buildValidationTool(t, "validator", "./scripts/validation/utxo_expiry_validator.go")
	h, args := validationNode(t)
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
	tip, err := h.Client.GetBestBlockHash()
	require.NoError(t, err)
	require.Equal(t, tip.String(), byName["index_availability"]["tip_hash"])
	require.EqualValues(t, 144, byName["index_availability"]["tip_height"])
	require.EqualValues(t, 3, byName["basic_query"]["total_results"])
	require.EqualValues(t, 1, byName["pagination"]["total_results"])
	require.EqualValues(t, 3, byName["pagination"]["next_total_results"])
	require.EqualValues(t, 0, byName["edge_cases"]["future_results"])
}

func TestReplayAuditCLI(t *testing.T) {
	tool := buildValidationTool(t, "audit", "./scripts/validation/replay_block_audit/main.go")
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

// Invoke the public wrappers from a directory outside the checkout.
// The build directory, TLS certificate and JSON paths all contain spaces.
func TestOperatorWrappers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Bash wrappers use POSIX paths")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("Bash is unavailable")
	}
	h, _ := validationNode(t)
	conn := h.RPCConfig()
	dir := filepath.Join(t.TempDir(), "caller dir")
	temp := filepath.Join(dir, "temp builds")
	require.NoError(t, os.MkdirAll(temp, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "rpc cert.pem"), conn.Certificates, 0600))

	run := func(script string, args ...string) []byte {
		t.Helper()
		path := filepath.Join(repoRootFromIntegration(t), "scripts", "validation", script)
		cmd := exec.Command(bash, append([]string{path}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "TMPDIR="+temp)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		files, err := os.ReadDir(temp)
		require.NoError(t, err)
		require.Empty(t, files)
		return out
	}
	run("quick_validate.sh", "obtcregtest", "--rpchost="+conn.Host,
		"--rpcuser="+conn.User, "--rpcpass="+conn.Pass, "--rpccert", "rpc cert.pem",
		"--start=145", "--end=288", "--max=3", "-o", "check results.json")
	data, err := os.ReadFile(filepath.Join(dir, "check results.json"))
	require.NoError(t, err)
	var check struct {
		Summary struct {
			Passed int `json:"passed"`
			Failed int `json:"failed"`
		} `json:"validation_summary"`
	}
	require.NoError(t, json.Unmarshal(data, &check))
	require.Equal(t, 6, check.Summary.Passed)
	require.Zero(t, check.Summary.Failed)

	online := run("devnet_replay_audit.sh", "-rpchost="+conn.Host,
		"-rpcuser="+conn.User, "-rpcpass="+conn.Pass, "-rpccert=rpc cert.pem",
		"-json", "-block-cache-dir=cache files", "-output=replay report.json", "-end=1")
	saved, err := os.ReadFile(filepath.Join(dir, "replay report.json"))
	require.NoError(t, err)
	require.JSONEq(t, string(saved), string(online))
	offline := run("devnet_replay_audit.sh", "-offline", "-block-cache-dir=cache files", "-json")
	var result struct {
		Summary struct {
			Blocks int `json:"audited_blocks"`
			Issues int `json:"issue_count"`
		} `json:"summary"`
	}
	require.NoError(t, json.Unmarshal(offline, &result))
	require.Equal(t, 2, result.Summary.Blocks)
	require.Zero(t, result.Summary.Issues)
}

// A reachable regtest node with an enabled expiry index can satisfy every
// smoke RPC. The public testnet check must still fail on the network name.
func TestTestnetSmokeRejectsRegtestNode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell and paths")
	}
	for _, tool := range []string{"bash", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("smoke script requires %s", tool)
		}
	}
	h, _ := validationNode(t)
	rpc := h.RPCConfig()
	dir := t.TempDir()
	// Keep the command independent of any user configuration files.
	wrapper := filepath.Join(dir, "isolated ctl")
	require.NoError(t, os.WriteFile(wrapper, []byte(`#!/bin/sh
exec "$TEST_OBTC_CTL" --configfile=empty.conf "$@"
`), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "empty.conf"), nil, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "rpc.cert"), rpc.Certificates, 0600))
	script := filepath.Join(repoRootFromIntegration(t), "scripts", "validation", "testnet_smoke.sh")
	cmd := exec.Command("bash", script, "--strict-expiryindex", "--btcctl", wrapper,
		"--rpcserver="+rpc.Host, "--rpccert=rpc.cert", "--rpcuser="+rpc.User, "--rpcpass="+rpc.Pass)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "TEST_OBTC_CTL="+buildValidationTool(t, "btcctl", "./cmd/btcctl"))
	out, err := cmd.CombinedOutput()
	require.Error(t, err)
	require.Equal(t, 1, cmd.ProcessState.ExitCode())
	require.Contains(t, string(out), "[FAIL] getblockchaininfo")
	for _, method := range []string{"getpeerinfo", "getchaintips", "getmempoolinfo", "getexpiryindexstats"} {
		require.Contains(t, string(out), "[ OK ] "+method)
	}
	require.Contains(t, string(out), "SMOKE CHECK FAILED")
}

// TestOperatorRunbookRPCExamples replays the sample on a fresh isolated
// node. The exact marker depends on the generated blocks. All the counts,
// amounts and network settings are deterministic at the documented height.
func TestOperatorRunbookRPCExamples(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join(repoRootFromIntegration(t), "NODE_OPERATOR_RUNBOOK.md"))
	require.NoError(t, err)
	_, section, ok := strings.Cut(strings.ReplaceAll(string(doc), "\r\n", "\n"),
		"### Reproduce an expiry and REAP sample\n")
	require.True(t, ok, "missing operator example")
	section, _, _ = strings.Cut(section, "\n## ")
	examples := strings.Split(section, "```json\n")
	require.Len(t, examples, 3)

	h, _ := validationNode(t)
	rpc := h.RPCConfig()
	dir := t.TempDir()
	conf := filepath.Join(dir, "btcctl.conf")
	cert := filepath.Join(dir, "rpc.cert")
	require.NoError(t, os.WriteFile(conf, []byte("rpcuser="+rpc.User+"\nrpcpass="+rpc.Pass+"\n"), 0600))
	require.NoError(t, os.WriteFile(cert, rpc.Certificates, 0600))
	ctl := buildValidationTool(t, "btcctl", "./cmd/btcctl")
	call := func(method string) string {
		t.Helper()
		return runCLI(t, ctl, "--obtcregtest", "--configfile="+conf, "--rpcserver="+rpc.Host,
			"--rpccert="+cert, method)
	}

	require.Equal(t, "144", call("getblockcount"))
	require.Equal(t, "0", call("getconnectioncount"))
	require.Contains(t, section, "obtc_reg_ctl getbestblockhash\n")
	require.Contains(t, section, "obtc_reg_ctl getblocktemplate\n")
	parent := call("getbestblockhash")
	tip, height, err := h.Client.GetBestBlock()
	require.NoError(t, err)
	require.Equal(t, tip.String(), parent)
	require.EqualValues(t, 144, height)
	var template struct {
		Parent string `json:"previousblockhash"`
		Height int32  `json:"height"`
	}
	require.NoError(t, json.Unmarshal([]byte(call("getblocktemplate")), &template))
	require.Equal(t, parent, template.Parent)
	require.Equal(t, height+1, template.Height)

	for i, method := range []string{"getexpiryindexstats", "getreapplan"} {
		t.Run(method, func(t *testing.T) {
			require.Contains(t, section, "obtc_reg_ctl "+method+"\n")
			example, _, ok := strings.Cut(examples[i+1], "\n```")
			require.True(t, ok, "missing closing fence")
			var want, got map[string]any
			require.NoError(t, json.Unmarshal([]byte(example), &want))
			require.NoError(t, json.Unmarshal([]byte(call(method)), &got))
			require.NotEmpty(t, want)
			if method == "getreapplan" {
				for _, obj := range []map[string]any{want, got} {
					marker, ok := obj["marker_hash"].(string)
					require.True(t, ok)
					data, err := hex.DecodeString(marker)
					require.NoError(t, err)
					require.Len(t, data, 32)
				}
				delete(want, "marker_hash")
				require.Equal(t, parent, got["parent_hash"])
				require.EqualValues(t, template.Height, got["height"])
			} else {
				require.Equal(t, parent, got["tip_hash"])
				require.EqualValues(t, height, got["tip_height"])
			}
			require.Subset(t, got, want)
		})
	}
}
