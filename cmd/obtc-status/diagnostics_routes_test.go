// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDevnetDiagnosticAvailability(t *testing.T) {
	offline := errors.New("node restarting")
	blocks := &fakeDevnetBlockFetcher{err: offline, listErr: offline}
	diag := &fakeDevnetDiagnosticsSource{reapErr: offline, expiryErr: offline}
	server := &devnetServer{
		cfg:     &config{Devnet: true, DevnetNodes: 2, NetworkName: "obtcregtest"},
		timeout: time.Minute, blockFetcher: blocks, diagnostics: diag,
	}
	h := server.routes()
	for _, path := range []string{"/block", "/blocks", "/reap", "/expiryindex"} {
		checkDashboardHTML(t, h, path+"?node=missing", []string{"unknown node"}, []string{offline.Error()})
		checkDashboardHTML(t, h, path, []string{offline.Error()}, []string{"Blocks Inspected", "Returned Rows", "Block Hash:"})
	}
	require.Equal(t, "node1", blocks.lastNode.Name)
	require.Equal(t, 20, blocks.lastLimit)
	require.Equal(t, 20, diag.lastReapCount)
	require.EqualValues(t, 0, diag.lastStart)
	require.EqualValues(t, -1, diag.lastEnd)
	require.Equal(t, 200, diag.lastLimit)
	for _, path := range []string{"/blocks?count=no", "/blocks?count=51", "/reap?count=0"} {
		checkDashboardHTML(t, h, path, []string{"block count"}, []string{offline.Error()})
	}
	server.diagnostics = nil
	for _, path := range []string{"/reap", "/expiryindex"} {
		require.Equal(t, http.StatusServiceUnavailable, readDashboard(h, path).Code)
	}

	// A later refresh must replace the failure with the current data.
	server.diagnostics = &fakeDevnetDiagnosticsSource{
		reap:   &devnetReapHistoryData{BestHeight: 27},
		expiry: &devnetExpiryIndexData{StartHeight: 0, EndHeight: 27},
	}
	server.blockFetcher = &fakeDevnetBlockFetcher{result: &devnetBlockResult{BlockHash: "sample"}}
	checkDashboardHTML(t, h, "/reap", []string{"Blocks Inspected", `name="count" value="20"`}, []string{offline.Error()})
	checkDashboardHTML(t, h, "/expiryindex", []string{"Returned Rows", `name="end" value="27"`, `name="limit" value="200"`}, []string{offline.Error()})
	checkDashboardHTML(t, h, "/block?node=node2&hash=sample", []string{"node2 | hash sample", "Block Hash: sample"}, []string{offline.Error()})
}

func TestLabDetailAvailability(t *testing.T) {
	empty := labServerForManifest(t, `{"nodes":[]}`).routes()
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "node restarting", http.StatusServiceUnavailable)
	}))
	defer rpc.Close()
	host := strings.TrimPrefix(rpc.URL, "http://")
	lab := labServerForManifest(t, `{"nodes":[{"name":"only","rpc_server":"`+host+`"}]}`).routes()
	for _, path := range []string{"/reap", "/expiryindex", "/commitment"} {
		checkDashboardHTML(t, empty, path, []string{"no lab nodes configured"}, nil)
		checkDashboardHTML(t, lab, path+"?node=missing", []string{"not found"}, []string{"node restarting"})
		checkDashboardHTML(t, lab, path, []string{"node restarting"}, nil)
		require.Equal(t, http.StatusServiceUnavailable, readDashboard(lab, path+".json").Code)
	}
}
