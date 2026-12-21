// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func newSmokeCommand(t *testing.T) (*wrapperFixture, string) {
	t.Helper()
	f := newWrapperFixture(t)
	path := filepath.Join(f.bin, "test ctl")
	const stub = `#!/bin/bash
set -eu
method=${!#}
printf '%s\n' "$method" >> "$TRACE.calls"
printf '%s\n' "$@" > "$TRACE.options"
if [[ "$method" == "$TOOL_STATUS" ]]; then
    echo "fixture failure" >&2
    exit 1
fi
printf '%s\n' '{"chain":"obtctestnet"}'
`
	if err := os.WriteFile(path, []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	return f, path
}

func TestSmokeAcceptsDocumentedAndSplitFlags(t *testing.T) {
	for _, equals := range []bool{false, true} {
		f, path := newSmokeCommand(t)
		args := []string{"--rpcuser", "test user", "--rpcpass", "fixture*?", "--rpcserver", "localhost:1111", "--rpccert", "my cert.pem", "--btcctl", path}
		if equals {
			var joined []string
			for i := 0; i < len(args); i += 2 {
				joined = append(joined, args[i]+"="+args[i+1])
			}
			args = joined
		}
		code, out := f.run(t, "testnet_smoke.sh", "", "", args...)
		if code != 0 || !strings.Contains(out, "SMOKE CHECK PASSED") || strings.Contains(out, "fixture*?") {
			t.Fatalf("equals=%t exit %d: %s", equals, code, out)
		}
		if calls := f.read(t, "calls"); len(calls) != 5 {
			t.Errorf("wanted five checks, got %v", calls)
		}
		options := f.read(t, "options")
		for _, want := range []string{"--obtctestnet", "--rpcuser=test user", "--rpcpass=fixture*?", "--rpcserver=localhost:1111", "--rpccert=my cert.pem"} {
			if !slices.Contains(options, want) {
				t.Errorf("missing %s", want)
			}
		}
	}
}

func TestSmokeFailurePolicy(t *testing.T) {
	for _, tc := range []struct {
		failure string
		strict  bool
		want    int
	}{
		{"getblockchaininfo", false, 1}, {"getchaintips", false, 1}, {"getmempoolinfo", true, 1},
		{"getexpiryindexstats", false, 0}, {"getexpiryindexstats", true, 1},
	} {
		f, path := newSmokeCommand(t)
		args := []string{"--btcctl", path, "--rpcuser", "u", "--rpcpass", "p"}
		if tc.strict {
			args = append(args, "--strict-expiryindex")
		}
		code, out := f.run(t, "testnet_smoke.sh", "", tc.failure, args...)
		if code != tc.want || (code == 0) != strings.Contains(out, "SMOKE CHECK PASSED") || len(f.read(t, "calls")) != 5 {
			t.Errorf("%s strict=%t exit %d: %s", tc.failure, tc.strict, code, out)
		}
	}
}

func TestSmokeRejectsMissingValues(t *testing.T) {
	for _, args := range [][]string{{"--rpcserver"}, {"--rpccert", "--strict-expiryindex"}, {"--rpcpass="}, {"--btcctl", ""}, {"--bad=fixture"}} {
		f, path := newSmokeCommand(t)
		code, out := f.run(t, "testnet_smoke.sh", "", "", append([]string{"--btcctl", path, "--rpcuser", "u", "--rpcpass", "p"}, args...)...)
		if code != 2 || strings.Contains(out, "fixture") || strings.Contains(out, "unbound variable") || out == "" {
			t.Errorf("invalid flags %v: exit %d, %s", args, code, out)
		}
		if _, err := os.Stat(f.trace + ".calls"); !os.IsNotExist(err) {
			t.Errorf("ran RPC despite invalid flags: %v", args)
		}
	}
}
