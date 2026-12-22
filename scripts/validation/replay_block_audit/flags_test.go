// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"io"
	"math"
	"strings"
	"testing"
)

func TestCommandRejectsWrappedArguments(t *testing.T) {
	cfg := cachedGenesis(t)
	for _, arg := range []string{"-start=4294967296", "-end=4294967296", "-start=-4294967296", "-end=-2",
		"-checkpoint-every=2147483648", "-progress-every=4294967296", "-rpc-retries=9223372036854775807", "-resume", "extra"} {
		text, code := auditCommand(t, "-offline", "-block-cache-dir="+cfg.BlockCacheDir, arg)
		if code == 0 || strings.Contains(text, "status=pass") {
			t.Errorf("accepted %s (exit %d)", arg, code)
		}
	}
}

func offlineArgs(extra ...string) []string {
	return append([]string{"-offline", "-block-cache-dir=fixture"}, extra...)
}

func TestAuditArgumentBounds(t *testing.T) {
	for _, args := range [][]string{
		{}, {"-offline"}, {"-rpcuser=fixture"}, {"-rpcpass=fixture"},
		offlineArgs("-start=-1"), offlineArgs("-end=2147483648"), offlineArgs("-start=2", "-end=1"),
		offlineArgs("-rpc-retries=-1"), offlineArgs("-rpc-retries=2147483647"), offlineArgs("-max-issues=-1"),
		offlineArgs("-progress-every=-1"), offlineArgs("-checkpoint-every=-1"), offlineArgs("-no-such-flag"),
	} {
		if _, err := parseFlags(args, io.Discard); err == nil {
			t.Errorf("accepted %+v", args)
		}
	}
	cfg, err := parseFlags(offlineArgs("-end=-1", "-start=2147483647", "-progress-every=0",
		"-checkpoint-every=0", "-rpc-retries=0", "-max-issues=0"), io.Discard)
	if err != nil || cfg.StartHeight != math.MaxInt32 || cfg.EndSet || cfg.ProgressEvery != 0 ||
		cfg.CheckpointEvery != 0 || cfg.RPCRetries != 0 || cfg.MaxIssues != 0 {
		t.Fatalf("zero settings %+v %v", cfg, err)
	}
	cfg, err = parseFlags(offlineArgs("-start=0", "-end=2147483647", "-progress-every=2147483647",
		"-checkpoint-every=2147483647", "-rpc-retries=2147483646"), io.Discard)
	if err != nil || !cfg.EndSet || cfg.EndHeight != math.MaxInt32 || cfg.ProgressEvery != math.MaxInt32 ||
		cfg.CheckpointEvery != math.MaxInt32 || cfg.RPCRetries != math.MaxInt32-1 {
		t.Fatalf("upper limits %+v %v", cfg, err)
	}
	help, code := auditCommand(t, "-help")
	if code != 0 || !strings.Contains(help, "-check-reap-selection") {
		t.Errorf("exit %d, help %s", code, help)
	}
}
