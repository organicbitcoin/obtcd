// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
)

func hashAt(height int32, id string) auditCall {
	return auditCall{"getblockhash", fmt.Sprintf("[%d]", height), id}
}
func rawBlock(id string, data []byte) auditCall {
	return auditCall{"getblock", fmt.Sprintf("[%q,0]", id), hex.EncodeToString(data)}
}

func TestAuditRetriesEachRead(t *testing.T) {
	id := testNet.GenesisHash.String()
	ok := []auditCall{{"getblockcount", "[]", 0}, chainInfo(testNet.Name), hashAt(0, id), rawBlock(id, blockBytes(t, testNet.GenesisBlock))}
	for i, call := range ok {
		t.Run(call.method, func(t *testing.T) {
			t.Parallel()
			fail := call
			fail.reply = btcjson.NewRPCError(btcjson.ErrRPCMisc, "temporarily unavailable")
			calls := append([]auditCall{}, ok[:i]...)
			calls = append(calls, fail)
			calls = append(calls, ok[i:]...)
			cfg := scriptedNode(t, calls...)
			var diagnostic bytes.Buffer
			cfg.RPCRetries, cfg.Verbose, cfg.logOutput = 1, true, &diagnostic
			client := nodeClient(t, cfg)
			if _, err := resolveTipHeight(client, cfg, testNet); err != nil {
				t.Fatal(err)
			}
			b, got, err := getBlockAtHeight(client, cfg, testNet, 0)
			if err != nil || b.BlockHash() != *testNet.GenesisHash || *got != *testNet.GenesisHash {
				t.Fatalf("read genesis %v, %v", got, err)
			}
			text := diagnostic.String()
			if strings.Count(text, "rpc retry") != 1 || !strings.Contains(text, "attempt=2/2") ||
				!strings.Contains(text, call.method) || !strings.Contains(text, "delay=1s") {
				t.Errorf("unexpected diagnostics %q", text)
			}
		})
	}
}

func TestRPCRetryExhaustion(t *testing.T) {
	last := errors.New("final error")
	for retries := range 2 {
		cfg := &config{RPCRetries: retries}
		calls := 0
		_, err := retryRPC(cfg, "test", func() (int, error) {
			calls++
			if calls == retries+1 {
				return 0, last
			}
			return 0, errors.New("first error")
		})
		if !errors.Is(err, last) || calls != retries+1 {
			t.Errorf("%d retries, got %d calls, error %v", retries, calls, err)
		}
	}
}
