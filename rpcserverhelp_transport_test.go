// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

func TestHelpTransports(t *testing.T) {
	// The same server instance accepts HTTP and WebSocket requests. Only
	// one usage line should appear for a method handled on both transports.
	want := func(websocket bool) string {
		methods := make(map[string]struct{})
		for name := range rpcHandlers {
			methods[name] = struct{}{}
		}
		if websocket {
			for name := range wsHandlers {
				methods[name] = struct{}{}
			}
		}
		lines := make([]string, 0, len(methods))
		for name := range methods {
			line, err := btcjson.MethodUsageText(name)
			require.NoError(t, err)
			lines = append(lines, line)
		}
		sort.Strings(lines)
		return strings.Join(lines, "\n")
	}
	httpUsage, wsUsage := want(false), want(true)
	require.NotEqual(t, httpUsage, wsUsage)
	for _, first := range []bool{false, true} {
		name := "HTTP first"
		if first {
			name = "WebSocket first"
		}
		t.Run(name, func(t *testing.T) {
			s := &rpcServer{helpCacher: newHelpCacher()}
			c := newNotificationClient(s)
			for _, ws := range []bool{first, !first, !first, first} {
				for _, param := range []*string{nil, btcjson.String("")} {
					cmd := btcjson.NewHelpCmd(param)
					if ws {
						got, err := handleWebsocketHelp(c, cmd)
						require.NoError(t, err)
						require.True(t, got == wsUsage, "incorrect WebSocket command list")
					} else {
						got, err := handleHelp(s, cmd, nil)
						require.NoError(t, err)
						require.True(t, got == httpUsage, "incorrect HTTP command list")
					}
				}
			}
		})
	}

	t.Run("per method", func(t *testing.T) {
		s := &rpcServer{helpCacher: newHelpCacher()}
		c := newNotificationClient(s)
		for _, name := range []string{"help", "getblock", "notifyreceived", "rescanblocks", "unknown_test_method"} {
			cmd := btcjson.NewHelpCmd(&name)
			httpResult, httpErr := handleHelp(s, cmd, nil)
			wsResult, wsErr := handleWebsocketHelp(c, cmd)
			check := func(result any, err error, wanted bool) {
				t.Helper()
				if wanted {
					require.NoError(t, err, name)
					require.NotEmpty(t, result, name)
					require.Contains(t, result, name)
					return
				}
				var e *btcjson.RPCError
				require.ErrorAs(t, err, &e)
				require.Equal(t, btcjson.ErrRPCInvalidParameter, e.Code)
				require.Nil(t, result)
			}
			_, both := rpcHandlers[name]
			_, extra := wsHandlers[name]
			check(httpResult, httpErr, both)
			check(wsResult, wsErr, both || extra)
			if both {
				require.Equal(t, httpResult, wsResult)
			}
		}
		_, err := handleWebsocketHelp(c, btcjson.NewSessionCmd())
		require.ErrorIs(t, err, btcjson.ErrRPCInternal)
	})
	t.Run("concurrent first use", func(t *testing.T) {
		cache := newHelpCacher()
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				ws := i%2 == 0
				expected := httpUsage
				if ws {
					expected = wsUsage
				}
				for range 4 {
					got, err := cache.rpcUsage(ws)
					if err != nil || got != expected {
						t.Errorf("wrong usage with websocket=%t, err=%v", ws, err)
						return
					}
				}
			}()
		}
		close(start)
		wg.Wait()
	})
}

// The client type can decode two generations of softfork data. Help should
// describe only the top-level keys emitted by this server.
func TestHelpChainInfoMatchesReply(t *testing.T) {
	saved := cfg
	t.Cleanup(func() { cfg = saved })
	cfg = &config{ObtcRegTest: true}
	server := newPreviewRPC(t, 2, 1)
	reply, err := handleGetBlockChainInfo(server, nil, nil)
	require.NoError(t, err)
	checkChainInfoHelp(t, reply.(*btcjson.GetBlockChainInfoResult))
}

func checkChainInfoHelp(t *testing.T, reply *btcjson.GetBlockChainInfoResult) {
	t.Helper()
	raw, err := json.Marshal(reply)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fields))

	help, err := newHelpCacher().rpcMethodHelp("getblockchaininfo")
	require.NoError(t, err)
	// Result keys at depth one have one leading space.
	var documented []string
	for _, match := range regexp.MustCompile(`(?m)^ "([^"]+)":`).FindAllStringSubmatch(help, -1) {
		if !reply.Pruned && match[1] == "pruneheight" {
			continue
		}
		documented = append(documented, match[1])
	}
	var returned []string
	for name := range fields {
		returned = append(returned, name)
	}
	require.ElementsMatch(t, returned, documented, help)
}
