// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btclog"
	"github.com/stretchr/testify/require"
)

func statusReply(t *testing.T, s *rpcServer, method, params string) btcjson.Response {
	t.Helper()
	raw := fmt.Sprintf(`{"jsonrpc":"2.0","id":"status","method":%q,"params":%s}`, method, params)
	var req btcjson.Request
	require.NoError(t, decodeRPCRequest([]byte(raw), &req))
	var reply btcjson.Response
	require.NoError(t, json.Unmarshal(s.processRequest(&req, true, nil), &reply))
	require.NotNil(t, reply.ID)
	require.Equal(t, "status", *reply.ID)
	return reply
}

func TestRPCStatusDispatch(t *testing.T) {
	s := &rpcServer{}
	version := statusReply(t, s, "version", "[]")
	require.Nil(t, version.Error)
	var versions map[string]btcjson.VersionResult
	require.NoError(t, json.Unmarshal(version.Result, &versions))
	api, found := versions["btcdjsonrpcapi"]
	require.True(t, found)
	require.Equal(t, fmt.Sprintf("%d.%d.%d", api.Major, api.Minor, api.Patch), api.VersionString)
	require.Equal(t, jsonrpcSemverString, api.VersionString)
	for _, tc := range []struct {
		method, params string
		want           *btcjson.RPCError
	}{
		{"getbalance", "[]", ErrRPCNoWallet},
		{"getnetworkinfo", "[]", ErrRPCUnimplemented},
		{"getmempoolentry", `["entry"]`, ErrRPCUnimplemented},
		{"version", "[1]", btcjson.ErrRPCInvalidParams},
		{"nosuchstatus", "[]", btcjson.ErrRPCMethodNotFound},
	} {
		t.Run(tc.method, func(t *testing.T) {
			reply := statusReply(t, s, tc.method, tc.params)
			require.NotNil(t, reply.Error)
			require.Equal(t, tc.want.Code, reply.Error.Code)
			require.NotEmpty(t, reply.Error.Message)
			if tc.want == ErrRPCUnimplemented || tc.want == ErrRPCNoWallet {
				require.Equal(t, tc.want.Message, reply.Error.Message)
			}
		})
	}
	result, err := s.standardCmdResult(&parsedRPCCmd{method: "nosuchstatus"}, nil)
	require.Nil(t, result)
	require.ErrorIs(t, err, btcjson.ErrRPCMethodNotFound)
}

func TestRPCDebugLevelChanges(t *testing.T) {
	for _, logger := range subsystemLoggers {
		defer logger.SetLevel(logger.Level())
	}
	s := &rpcServer{}
	run := func(level string) btcjson.Response {
		return statusReply(t, s, "debuglevel", fmt.Sprintf("[%q]", level))
	}
	shown := run("show")
	require.Nil(t, shown.Error)
	var text string
	require.NoError(t, json.Unmarshal(shown.Result, &text))
	require.Equal(t, fmt.Sprintf("Supported subsystems %v", supportedSubsystems()), text)
	require.Nil(t, run("warn").Error)
	updated := run("SRVR=info,CHAN=debug")
	require.Nil(t, updated.Error)
	require.JSONEq(t, `"Done."`, string(updated.Result))
	for _, spec := range []string{"unknown", "SRVR=warn,CHAN=other", "SRVR=debug,NONE=info"} {
		result := run(spec)
		require.NotNil(t, result.Error)
		require.Equal(t, btcjson.ErrRPCInvalidParams.Code, result.Error.Code)
		require.Equal(t, btclog.LevelInfo, srvrLog.Level())
		require.Equal(t, btclog.LevelDebug, chanLog.Level())
		require.Equal(t, btclog.LevelWarn, peerLog.Level())
	}
}

func TestRPCDeploymentStatusNames(t *testing.T) {
	for state, name := range map[blockchain.ThresholdState]string{
		blockchain.ThresholdDefined:  "defined",
		blockchain.ThresholdStarted:  "started",
		blockchain.ThresholdLockedIn: "lockedin",
		blockchain.ThresholdActive:   "active",
		blockchain.ThresholdFailed:   "failed",
	} {
		got, err := softForkStatus(state)
		require.NoError(t, err)
		require.Equal(t, name, got)
	}
	name, err := softForkStatus(blockchain.ThresholdState(255))
	require.ErrorContains(t, err, "unknown deployment state")
	require.Empty(t, name)
}
