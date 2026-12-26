// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/internal/rpcwire"
)

type rpcCaller interface {
	Call(ctx context.Context, method string, params []interface{}, result interface{}) error
}

type jsonRPCCaller struct {
	endpoint   string
	user       string
	pass       string
	httpClient *http.Client
	useTLS     bool
}

func newJSONRPCCaller(cfg *config) (*jsonRPCCaller, error) {
	return newJSONRPCCallerForEndpoint(cfg, cfg.RPCServer)
}

func newJSONRPCCallerForEndpoint(cfg *config, endpoint string) (*jsonRPCCaller, error) {
	transport := &http.Transport{
		DialContext: (&net.Dialer{Timeout: cfg.RPCTimeout}).DialContext,
	}

	if !cfg.NoTLS {
		tlsCfg := &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: cfg.TLSSkipVerify,
		}
		if !cfg.TLSSkipVerify && cfg.RPCCert != "" {
			pem, err := os.ReadFile(cfg.RPCCert)
			if err != nil {
				return nil, fmt.Errorf("unable to read RPC cert: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("unable to parse RPC cert PEM")
			}
			tlsCfg.RootCAs = pool
		}
		transport.TLSClientConfig = tlsCfg
	}

	return &jsonRPCCaller{
		endpoint: endpoint,
		user:     cfg.RPCUser,
		pass:     cfg.RPCPassword,
		useTLS:   !cfg.NoTLS,
		httpClient: &http.Client{
			Timeout:   cfg.RPCTimeout,
			Transport: transport,
		},
	}, nil
}

func (c *jsonRPCCaller) Call(ctx context.Context, method string, params []interface{}, result interface{}) error {
	const requestID = 1
	req, err := btcjson.NewRequest(btcjson.RpcVersion1, requestID, method, params)
	if err != nil {
		return err
	}

	body, err := json.Marshal(req)
	if err != nil {
		return err
	}

	scheme := "http"
	if c.useTLS {
		scheme = "https"
	}

	endpoint := url.URL{Scheme: scheme, Host: c.endpoint}
	httpReq, err := http.NewRequestWithContext(
		ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body),
	)
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.SetBasicAuth(c.user, c.pass)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return err
	}

	respBody, readErr := io.ReadAll(resp.Body)
	if err := errors.Join(readErr, resp.Body.Close()); err != nil {
		return fmt.Errorf("%s response: %w", method, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if len(respBody) == 0 {
			return fmt.Errorf("%d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
		}
		return fmt.Errorf("%s", respBody)
	}

	var rpcResp btcjson.Response
	if err := json.Unmarshal(respBody, &rpcResp); err != nil {
		return err
	}
	if rpcResp.Error != nil {
		return rpcResp.Error
	}
	// Successful responses must echo the numeric request ID. A null
	// value cannot populate a required status field. Unmarshalling it
	// directly into a Go struct would silently keep zero or stale values.
	if rpcResp.ID == nil {
		return fmt.Errorf("%s: missing response ID", method)
	}
	if id, ok := (*rpcResp.ID).(float64); !ok || id != requestID {
		return fmt.Errorf("%s: unexpected response ID", method)
	}
	if result == nil {
		return nil
	}
	if len(rpcResp.Result) == 0 || bytes.Equal(rpcResp.Result, []byte("null")) {
		return fmt.Errorf("%s: missing RPC result", method)
	}

	return json.Unmarshal(rpcResp.Result, result)
}

type chainStatus struct {
	Name                 string  `json:"name"`
	Blocks               int32   `json:"blocks"`
	Headers              int32   `json:"headers"`
	HeaderLag            int32   `json:"header_lag"`
	BestBlockHash        string  `json:"best_block_hash"`
	Difficulty           float64 `json:"difficulty"`
	MedianTimeUnix       int64   `json:"median_time_unix"`
	TipTimeUnix          int64   `json:"tip_time_unix"`
	TipAgeSeconds        int64   `json:"tip_age_seconds"`
	InitialBlockDownload bool    `json:"initial_block_download"`
	VerificationProgress float64 `json:"verification_progress"`
}

type peerStatus struct {
	Count    int `json:"count"`
	Inbound  int `json:"inbound"`
	Outbound int `json:"outbound"`
	SyncPeer int `json:"sync_peer_count"`
}

type mempoolStatus struct {
	Transactions int64 `json:"transactions"`
	Bytes        int64 `json:"bytes"`
}

type tipStatus struct {
	ActiveHeight int32  `json:"active_height"`
	ActiveHash   string `json:"active_hash"`
	ForkCount    int    `json:"fork_count"`
}

type expiryIndexStatus struct {
	Available bool `json:"available"`
	btcjson.ExpiryIndexStatsResult
	Error string `json:"error,omitempty"`
}

type expiryCommitmentStatus struct {
	Available          bool   `json:"available"`
	Enabled            bool   `json:"enabled"`
	Root               string `json:"root,omitempty"`
	TipHeight          int32  `json:"tip_height"`
	TipHash            string `json:"tip_hash,omitempty"`
	EnableAtHeight     int32  `json:"enable_at_height"`
	Active             bool   `json:"active"`
	ActiveAtNextHeight bool   `json:"active_at_next_height"`
	Error              string `json:"error,omitempty"`
}

type reapPlanStatus struct {
	Available   bool   `json:"available"`
	Enabled     bool   `json:"enabled"`
	Active      bool   `json:"active"`
	Height      int32  `json:"height"`
	ParentHash  string `json:"parent_hash,omitempty"`
	Picked      int    `json:"picked"`
	TaxTotal    int64  `json:"tax_total"`
	RefundTotal int64  `json:"refund_total"`
	EstWeight   int64  `json:"est_weight"`
	MarkerHash  string `json:"marker_hash,omitempty"`
	Reason      string `json:"reason,omitempty"`
	Error       string `json:"error,omitempty"`
}

// These predicates describe the presence of measurements, independent of
// activation or agreement with the sampled tip.
func (s expiryIndexStatus) HasStats() bool    { return s.Available && !s.Disabled }
func (s expiryCommitmentStatus) HasTip() bool { return s.Available && s.Enabled }
func (s reapPlanStatus) HasPlan() bool        { return s.Available && s.Enabled }

type statusSnapshot struct {
	GeneratedAt      time.Time              `json:"generated_at"`
	RPCServer        string                 `json:"rpc_server"`
	Chain            chainStatus            `json:"chain"`
	Peers            peerStatus             `json:"peers"`
	Mempool          mempoolStatus          `json:"mempool"`
	Tips             tipStatus              `json:"tips"`
	ExpiryIndex      expiryIndexStatus      `json:"expiry_index"`
	ExpiryCommitment expiryCommitmentStatus `json:"expiry_commitment"`
	ReapPlan         reapPlanStatus         `json:"reap_plan"`
	Warnings         []string               `json:"warnings,omitempty"`
}

type statusCollector struct {
	rpc       rpcCaller
	rpcServer string
	network   string
}

// Decode only the status fields. The full RPC result has version-dependent
// soft fork data, and a custom decoder may reset a missing height to zero.
type statusChainInfo struct {
	Chain                string  `json:"chain"`
	Blocks               int32   `json:"blocks"`
	Headers              int32   `json:"headers"`
	BestBlockHash        string  `json:"bestblockhash"`
	Difficulty           float64 `json:"difficulty"`
	MedianTime           int64   `json:"mediantime"`
	VerificationProgress float64 `json:"verificationprogress"`
	InitialBlockDownload bool    `json:"initialblockdownload"`
}

// A deadline can expire while a complete reply is being decoded. Stop
// between calls and do not publish a snapshot after the final deadline.
func callStatusRPC(ctx context.Context, caller rpcCaller, method string, params []any, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := caller.Call(ctx, method, params, result); err != nil {
		return err
	}
	return ctx.Err()
}

// Both omitted and null heights leave the invalid initial value in place.
func readChainInfo(ctx context.Context, caller rpcCaller, network string) (*statusChainInfo, error) {
	info := statusChainInfo{Blocks: -1, Headers: -1}
	if err := callStatusRPC(ctx, caller, "getblockchaininfo", nil, &info); err != nil {
		return nil, err
	}
	if info.Chain == "" || network != "" && info.Chain != network {
		return nil, fmt.Errorf("node reports chain %q, expected %q", info.Chain, network)
	}
	// Older snapshots can report -1 for an unknown header height.
	if info.Blocks < 0 || info.Headers < -1 {
		return nil, fmt.Errorf("missing or invalid chain height")
	}
	hash, err := checkedBlockHash(info.BestBlockHash)
	if err != nil {
		return nil, fmt.Errorf("invalid chain tip: %w", err)
	}
	info.BestBlockHash = hash
	return &info, nil
}

// Sample the best block on both sides of the report. A block can arrive
// between any two RPC calls, including a reorganization at the same height.
// Retry once within the existing request deadline.
func (c *statusCollector) Snapshot(ctx context.Context) (*statusSnapshot, error) {
	info, err := readChainInfo(ctx, c.rpc, c.network)
	if err != nil {
		return nil, err
	}
	for range 2 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		snapshot, err := c.snapshotAtTip(ctx, info)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		after, err := readChainInfo(ctx, c.rpc, info.Chain)
		if err != nil {
			return nil, err
		}
		if after.Blocks == info.Blocks && after.BestBlockHash == info.BestBlockHash &&
			snapshot.Tips.ActiveHeight == info.Blocks && snapshot.Tips.ActiveHash == info.BestBlockHash {
			return snapshot, nil
		}
		info = after
	}
	return nil, fmt.Errorf("inconsistent chain tip during status collection")
}

func (c *statusCollector) snapshotAtTip(ctx context.Context, chainInfo *statusChainInfo) (*statusSnapshot, error) {
	var (
		peerInfo    []btcjson.GetPeerInfoResult
		mempoolInfo = btcjson.GetMempoolInfoResult{Size: -1, Bytes: -1}
		chainTips   []*struct {
			Height *int32 `json:"height"`
			Hash   string `json:"hash"`
			Status string `json:"status"`
		}
	)
	if err := callStatusRPC(ctx, c.rpc, "getpeerinfo", nil, &peerInfo); err != nil {
		return nil, err
	}
	if err := callStatusRPC(ctx, c.rpc, "getmempoolinfo", nil, &mempoolInfo); err != nil {
		return nil, err
	}
	if mempoolInfo.Size < 0 || mempoolInfo.Bytes < 0 {
		return nil, fmt.Errorf("missing or negative mempool counters")
	}
	if err := callStatusRPC(ctx, c.rpc, "getchaintips", nil, &chainTips); err != nil {
		return nil, err
	}

	var header btcjson.GetBlockHeaderVerboseResult
	tipTimeUnix := chainInfo.MedianTime
	var warnings []string
	err := callStatusRPC(ctx, c.rpc, "getblockheader", []any{chainInfo.BestBlockHash, true}, &header)
	if err == nil && header.Time > 0 && strings.EqualFold(header.Hash, chainInfo.BestBlockHash) && header.Height == chainInfo.Blocks {
		tipTimeUnix = header.Time
	} else {
		warnings = append(warnings, "tip header unavailable or inconsistent, using median time")
	}
	now := time.Now().UTC()
	var age int64
	if tipTimeUnix > 0 {
		age = max(int64(0), now.Unix()-tipTimeUnix)
	}
	var lag int32
	if chainInfo.Headers > chainInfo.Blocks {
		lag = chainInfo.Headers - chainInfo.Blocks
	}
	snapshot := &statusSnapshot{
		GeneratedAt: now,
		Warnings:    warnings,
		RPCServer:   c.rpcServer,
		Chain: chainStatus{
			Name:                 chainInfo.Chain,
			Blocks:               chainInfo.Blocks,
			Headers:              chainInfo.Headers,
			HeaderLag:            lag,
			BestBlockHash:        chainInfo.BestBlockHash,
			Difficulty:           chainInfo.Difficulty,
			MedianTimeUnix:       chainInfo.MedianTime,
			TipTimeUnix:          tipTimeUnix,
			TipAgeSeconds:        age,
			InitialBlockDownload: chainInfo.InitialBlockDownload,
			VerificationProgress: chainInfo.VerificationProgress,
		},
		Mempool: mempoolStatus{
			Transactions: mempoolInfo.Size,
			Bytes:        mempoolInfo.Bytes,
		},
		ExpiryIndex: expiryIndexStatus{
			Available: false,
		},
		ExpiryCommitment: expiryCommitmentStatus{
			Available: false,
		},
		ReapPlan: reapPlanStatus{
			Available: false,
		},
	}

	for _, peer := range peerInfo {
		snapshot.Peers.Count++
		if peer.Inbound {
			snapshot.Peers.Inbound++
		} else {
			snapshot.Peers.Outbound++
		}
		if peer.SyncNode {
			snapshot.Peers.SyncPeer++
		}
	}

	active := false
	for _, tip := range chainTips {
		if tip == nil {
			return nil, fmt.Errorf("empty chain tip entry")
		}
		switch tip.Status {
		case "active":
			if active {
				return nil, fmt.Errorf("multiple active chain tips")
			}
			active = true
			if tip.Height == nil || *tip.Height < 0 {
				return nil, fmt.Errorf("missing or negative active tip height")
			}
			snapshot.Tips.ActiveHeight = *tip.Height
			snapshot.Tips.ActiveHash = strings.ToLower(tip.Hash)
		default:
			snapshot.Tips.ForkCount++
		}
	}

	if !active {
		return nil, fmt.Errorf("missing active chain tip")
	}
	c.fillOptionalSections(ctx, snapshot)
	sort.Strings(snapshot.Warnings)
	return snapshot, nil
}

// A zero height, amount or count can be meaningful. Check that enabled
// features explicitly supplied these values before displaying them.
func (c *statusCollector) readFeature(ctx context.Context, method string, result any) error {
	var raw json.RawMessage
	if err := callStatusRPC(ctx, c.rpc, method, nil, &raw); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if err := json.Unmarshal(raw, result); err != nil {
		return err
	}
	required := []string{"enabled"}
	switch v := result.(type) {
	case *btcjson.ExpiryIndexStatsResult:
		required = []string{"disabled"}
		if !v.Disabled {
			required = append(required, "tip_height", "total_utxos", "total_expiry_keys")
		}
		tip, err := rpcwire.OptionalBlockHash(fields["tip_hash"])
		if err != nil || (v.Disabled && tip != "") {
			return fmt.Errorf("%s: invalid index block hash", method)
		}
		v.TipHash = tip
	case *btcjson.GetExpiryCommitmentResult:
		if v.Enabled {
			required = append(required, "active", "active_at_next_height", "tip_height", "enable_at_height")
			if _, err := checkedBlockHash(v.Root); err != nil {
				return fmt.Errorf("%s: invalid commitment root", method)
			}
		}
	case *btcjson.GetReapPlanResult:
		parent, err := rpcwire.OptionalBlockHash(fields["parent_hash"])
		if err != nil || (!v.Enabled && parent != "") {
			return fmt.Errorf("%s: invalid parent block hash", method)
		}
		v.ParentHash = parent
		if v.Enabled {
			required = append(required, "active", "height", "picked", "tax_total", "refund_total", "est_weight")
		}
	}
	for _, name := range required {
		if value := fields[name]; len(value) == 0 || bytes.Equal(value, []byte("null")) {
			return fmt.Errorf("%s: missing %s", method, name)
		}
	}
	return nil
}

func (c *statusCollector) fillOptionalSections(ctx context.Context, snapshot *statusSnapshot) {
	// An index being initialized can have a tip of -1. Counters are
	// always present for an enabled index, including when both are zero.
	var stats btcjson.ExpiryIndexStatsResult
	if err := c.readFeature(ctx, "getexpiryindexstats", &stats); err != nil {
		snapshot.ExpiryIndex.Error = err.Error()
		snapshot.Warnings = append(snapshot.Warnings, "getexpiryindexstats failed")
	} else if stats.TipHeight < -1 || !stats.ValidCounts() {
		snapshot.ExpiryIndex.Error = "missing or invalid expiry index counters"
		snapshot.Warnings = append(snapshot.Warnings, snapshot.ExpiryIndex.Error)
	} else if stats.Disabled {
		snapshot.ExpiryIndex.Available = true
		snapshot.ExpiryIndex.Disabled = true
	} else if stats.TipHash != "" && (stats.TipHeight < 0 ||
		stats.TipHeight == snapshot.Chain.Blocks && !strings.EqualFold(stats.TipHash, snapshot.Chain.BestBlockHash)) {
		snapshot.ExpiryIndex.Error = "expiry index block does not match the chain tip"
		snapshot.Warnings = append(snapshot.Warnings, snapshot.ExpiryIndex.Error)
	} else {
		snapshot.ExpiryIndex = expiryIndexStatus{Available: true, ExpiryIndexStatsResult: stats}
		if stats.TipHeight != snapshot.Chain.Blocks {
			snapshot.Warnings = append(snapshot.Warnings, "expiry index height differs from chain tip")
		}
	}

	var commitment btcjson.GetExpiryCommitmentResult
	if err := c.readFeature(ctx, "getexpirycommitment", &commitment); err != nil {
		snapshot.ExpiryCommitment.Error = err.Error()
		snapshot.Warnings = append(snapshot.Warnings, "getexpirycommitment failed")
	} else if !commitment.ValidActivation() {
		snapshot.ExpiryCommitment.Error = "inconsistent expiry commitment activation"
		snapshot.Warnings = append(snapshot.Warnings, snapshot.ExpiryCommitment.Error)
	} else if commitment.Enabled && (commitment.TipHeight != snapshot.Chain.Blocks || !strings.EqualFold(commitment.TipHash, snapshot.Chain.BestBlockHash)) {
		snapshot.ExpiryCommitment.Error = "expiry commitment does not match the chain tip"
		snapshot.Warnings = append(snapshot.Warnings, snapshot.ExpiryCommitment.Error)
	} else {
		snapshot.ExpiryCommitment.Available = true
		snapshot.ExpiryCommitment.Enabled = commitment.Enabled
		snapshot.ExpiryCommitment.Root = strings.ToLower(commitment.Root)
		snapshot.ExpiryCommitment.TipHeight = commitment.TipHeight
		snapshot.ExpiryCommitment.TipHash = strings.ToLower(commitment.TipHash)
		snapshot.ExpiryCommitment.EnableAtHeight = commitment.EnableAtHeight
		snapshot.ExpiryCommitment.Active = commitment.Active
		snapshot.ExpiryCommitment.ActiveAtNextHeight = commitment.ActiveAtNextHeight
	}

	var reapPlan btcjson.GetReapPlanResult
	if err := c.readFeature(ctx, "getreapplan", &reapPlan); err != nil {
		snapshot.ReapPlan.Error = err.Error()
		snapshot.Warnings = append(snapshot.Warnings, "getreapplan failed")
	} else if err := reapPlan.ValidateSummary(); err != nil {
		snapshot.ReapPlan.Error = err.Error()
		snapshot.Warnings = append(snapshot.Warnings, snapshot.ReapPlan.Error)
	} else if reapPlan.Enabled && int64(reapPlan.Height) != int64(snapshot.Chain.Blocks)+1 {
		snapshot.ReapPlan.Error = "REAP plan does not match the next block height"
		snapshot.Warnings = append(snapshot.Warnings, snapshot.ReapPlan.Error)
	} else if reapPlan.ParentHash != "" && reapPlan.ParentHash != snapshot.Chain.BestBlockHash {
		snapshot.ReapPlan.Error = "REAP plan parent does not match the chain tip"
		snapshot.Warnings = append(snapshot.Warnings, snapshot.ReapPlan.Error)
	} else {
		snapshot.ReapPlan.Available = true
		snapshot.ReapPlan.ParentHash = reapPlan.ParentHash
		snapshot.ReapPlan.Enabled = reapPlan.Enabled
		snapshot.ReapPlan.Active = reapPlan.Active
		snapshot.ReapPlan.Height = reapPlan.Height
		snapshot.ReapPlan.Picked = reapPlan.Picked
		snapshot.ReapPlan.TaxTotal = reapPlan.TaxTotal
		snapshot.ReapPlan.RefundTotal = reapPlan.RefundTotal
		snapshot.ReapPlan.EstWeight = reapPlan.EstWeight
		snapshot.ReapPlan.MarkerHash = reapPlan.MarkerHash
		snapshot.ReapPlan.Reason = reapPlan.Reason
	}
}

type statusServer struct {
	collector *statusCollector
	refresh   time.Duration
	timeout   time.Duration
}

func (s *statusServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleHTML)
	mux.HandleFunc("/status", s.handleJSON)
	mux.HandleFunc("/healthz", s.handleHealth)
	return mux
}

func (s *statusServer) handleHTML(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
	defer cancel()

	snapshot, err := s.collector.Snapshot(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}

	view := struct {
		RefreshSeconds int
		Snapshot       *statusSnapshot
	}{
		RefreshSeconds: maxInt(1, int(s.refresh/time.Second)),
		Snapshot:       snapshot,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := statusTemplate.Execute(w, view); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *statusServer) handleJSON(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
	defer cancel()

	snapshot, err := s.collector.Snapshot(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(snapshot)
}

func (s *statusServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
	defer cancel()

	if _, err := s.collector.Snapshot(ctx); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ok\n")
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

var statusTemplate = template.Must(template.New("status").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta http-equiv="refresh" content="{{.RefreshSeconds}}">
  <title>OBTC Status</title>
  <style>
    body { font-family: sans-serif; margin: 2rem; color: #1f2937; }
    h1, h2 { margin-bottom: 0.4rem; }
    table { border-collapse: collapse; width: 100%; margin-bottom: 1.5rem; }
    th, td { border: 1px solid #d1d5db; padding: 0.5rem; text-align: left; }
    th { background: #f3f4f6; }
    code { background: #f3f4f6; padding: 0.1rem 0.3rem; }
    .warn { color: #b45309; }
  </style>
</head>
<body>
  <h1>OBTC Status</h1>
  <p>Generated at <code>{{.Snapshot.GeneratedAt}}</code> from <code>{{.Snapshot.RPCServer}}</code>.</p>

  <h2>Chain</h2>
  <table>
    <tr><th>Network</th><td>{{.Snapshot.Chain.Name}}</td></tr>
    <tr><th>Blocks</th><td>{{.Snapshot.Chain.Blocks}}</td></tr>
    {{if lt .Snapshot.Chain.Headers 0}}
    <tr><th>Headers</th><td>Unavailable</td></tr>
    <tr><th>Header Lag</th><td>Unavailable</td></tr>
    {{else}}
    <tr><th>Headers</th><td>{{.Snapshot.Chain.Headers}}</td></tr>
    <tr><th>Header Lag</th><td>{{.Snapshot.Chain.HeaderLag}}</td></tr>
    {{end}}
    <tr><th>Difficulty</th><td>{{printf "%.4f" .Snapshot.Chain.Difficulty}}</td></tr>
    <tr><th>IBD</th><td>{{.Snapshot.Chain.InitialBlockDownload}}</td></tr>
    <tr><th>Best Block</th><td><code>{{.Snapshot.Chain.BestBlockHash}}</code></td></tr>
  </table>

  <h2>Network</h2>
  <table>
    <tr><th>Peers</th><td>{{.Snapshot.Peers.Count}}</td></tr>
    <tr><th>Inbound</th><td>{{.Snapshot.Peers.Inbound}}</td></tr>
    <tr><th>Outbound</th><td>{{.Snapshot.Peers.Outbound}}</td></tr>
    <tr><th>Sync Peers</th><td>{{.Snapshot.Peers.SyncPeer}}</td></tr>
    <tr><th>Fork Tips</th><td>{{.Snapshot.Tips.ForkCount}}</td></tr>
    <tr><th>Active Tip</th><td>{{.Snapshot.Tips.ActiveHeight}} / <code>{{.Snapshot.Tips.ActiveHash}}</code></td></tr>
  </table>

  <h2>Mempool</h2>
  <table>
    <tr><th>Transactions</th><td>{{.Snapshot.Mempool.Transactions}}</td></tr>
    <tr><th>Bytes</th><td>{{.Snapshot.Mempool.Bytes}}</td></tr>
  </table>

  <h2>Expiry Index</h2>
  <table>
    <tr><th>Available</th><td>{{.Snapshot.ExpiryIndex.Available}}</td></tr>
    {{if .Snapshot.ExpiryIndex.Available}}
    <tr><th>Disabled</th><td>{{.Snapshot.ExpiryIndex.Disabled}}</td></tr>
    {{end}}
    {{if .Snapshot.ExpiryIndex.HasStats}}
    <tr><th>Tip Height</th><td>{{.Snapshot.ExpiryIndex.TipHeight}}</td></tr>
    {{with .Snapshot.ExpiryIndex.TipHash}}
    <tr><th>Index Block Hash</th><td>{{.}}</td></tr>
    {{end}}
    <tr><th>Total UTXOs</th><td>{{.Snapshot.ExpiryIndex.TotalUTXOs}}</td></tr>
    <tr><th>Total Expiry Keys</th><td>{{.Snapshot.ExpiryIndex.TotalExpiryKeys}}</td></tr>
    {{end}}
    <tr><th>Error</th><td>{{.Snapshot.ExpiryIndex.Error}}</td></tr>
  </table>

  <h2>Expiry Commitment</h2>
  <table>
    <tr><th>Available</th><td>{{.Snapshot.ExpiryCommitment.Available}}</td></tr>
    {{if .Snapshot.ExpiryCommitment.Available}}
    <tr><th>Enabled</th><td>{{.Snapshot.ExpiryCommitment.Enabled}}</td></tr>
    {{end}}
    {{if .Snapshot.ExpiryCommitment.HasTip}}
    <tr><th>Tip Height</th><td>{{.Snapshot.ExpiryCommitment.TipHeight}}</td></tr>
    <tr><th>Active</th><td>{{.Snapshot.ExpiryCommitment.Active}}</td></tr>
    <tr><th>Active At Next Height</th><td>{{.Snapshot.ExpiryCommitment.ActiveAtNextHeight}}</td></tr>
    <tr><th>Root</th><td><code>{{.Snapshot.ExpiryCommitment.Root}}</code></td></tr>
    {{end}}
    <tr><th>Error</th><td>{{.Snapshot.ExpiryCommitment.Error}}</td></tr>
  </table>

  <h2>REAP Plan</h2>
  <table>
    <tr><th>Available</th><td>{{.Snapshot.ReapPlan.Available}}</td></tr>
    {{if .Snapshot.ReapPlan.Available}}
    <tr><th>Enabled</th><td>{{.Snapshot.ReapPlan.Enabled}}</td></tr>
    {{end}}
    {{if .Snapshot.ReapPlan.HasPlan}}
    <tr><th>Active</th><td>{{.Snapshot.ReapPlan.Active}}</td></tr>
    <tr><th>Next Height</th><td>{{.Snapshot.ReapPlan.Height}}</td></tr>
    {{if .Snapshot.ReapPlan.ParentHash}}<tr><th>Parent Block Hash</th><td>{{.Snapshot.ReapPlan.ParentHash}}</td></tr>{{end}}
    <tr><th>Picked</th><td>{{.Snapshot.ReapPlan.Picked}}</td></tr>
    <tr><th>Tax Total</th><td>{{.Snapshot.ReapPlan.TaxTotal}}</td></tr>
    <tr><th>Refund Total</th><td>{{.Snapshot.ReapPlan.RefundTotal}}</td></tr>
    <tr><th>Estimated Weight</th><td>{{.Snapshot.ReapPlan.EstWeight}}</td></tr>
    <tr><th>Marker Hash</th><td><code>{{.Snapshot.ReapPlan.MarkerHash}}</code></td></tr>
    {{end}}
    <tr><th>Reason</th><td>{{.Snapshot.ReapPlan.Reason}}</td></tr>
    <tr><th>Error</th><td>{{.Snapshot.ReapPlan.Error}}</td></tr>
  </table>

  {{if .Snapshot.Warnings}}
  <h2>Warnings</h2>
  <ul>
    {{range .Snapshot.Warnings}}<li class="warn">{{.}}</li>{{end}}
  </ul>
  {{end}}
</body>
</html>`))
