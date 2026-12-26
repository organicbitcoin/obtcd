// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build !windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func newSmokeCommand(t *testing.T) (*wrapperFixture, string) {
	t.Helper()
	f := newWrapperFixture(t)
	// Resolve the interpreter before isolating PATH. The macOS launcher
	// writes an xcrun cache into the wrapper's otherwise empty TMPDIR.
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("JSON smoke checks require python3")
	}
	python, err := exec.Command("python3", "-c", "import sys; print(sys.executable)").Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(strings.TrimSpace(string(python)), filepath.Join(f.bin, "python3")); err != nil {
		t.Fatal(err)
	}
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
if [[ "$method" == "$BUILD_STATUS" ]]; then
    printf '%s\n' "$TOOL_STATUS"
    exit 0
fi
case "$method" in
    getblockchaininfo) echo '{"chain":"obtctestnet","blocks":0}' ;;
    getpeerinfo) echo '[]' ;;
    getchaintips) echo '[{"status":"active","height":0}]' ;;
    getmempoolinfo) echo '{"size":0,"bytes":0}' ;;
    getexpiryindexstats) echo '{"disabled":false,"tip_height":0,"total_utxos":0,"total_expiry_keys":0}' ;;
    *) exit 9 ;;
esac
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

func TestSmokeRejectsUnavailableDataOnSuccessfulExit(t *testing.T) {
	for _, tc := range []struct {
		method, reply string
		strict        bool
		code          int
	}{
		{"getblockchaininfo", `{"chain":"obtcregtest","blocks":120}`, false, 1},
		{"getblockchaininfo", `{"chain":"obtctestnet","blocks":true}`, false, 1},
		{"getblockchaininfo", "null", false, 1},
		{"getpeerinfo", `[null]`, false, 1},
		{"getchaintips", `[]`, false, 1},
		{"getchaintips", `[{"status":"active","height":1},{"status":"active","height":1}]`, true, 1},
		{"getmempoolinfo", `{"size":0,"bytes":-1}`, false, 1},
		{"getexpiryindexstats", `{"disabled":true}`, true, 1},
		{"getexpiryindexstats", `{"disabled":true}`, false, 0},
		{"getexpiryindexstats", `{"disabled":false}`, true, 1},
		{"getexpiryindexstats", `{"disabled":false,"tip_height":7,"total_utxos":2,"total_expiry_keys":0}`, true, 1},
		{"getexpiryindexstats", `{"disabled":false,"tip_height":7,"total_utxos":2,"total_expiry_keys":3}`, true, 1},
		{"getexpiryindexstats", `{"disabled":false,"tip_height":7,"total_utxos":0,"total_expiry_keys":1}`, false, 0},
		{"getexpiryindexstats", "malformed", true, 1},
		{"getexpiryindexstats", "", false, 0},
	} {
		f, path := newSmokeCommand(t)
		args := []string{"--btcctl", path, "--rpcuser", "u", "--rpcpass", "p"}
		if tc.strict {
			args = append(args, "--strict-expiryindex")
		}
		code, out := f.run(t, "testnet_smoke.sh", tc.method, tc.reply, args...)
		if code != tc.code || (code == 0) != strings.Contains(out, "SMOKE CHECK PASSED") || code == 0 && !strings.Contains(out, "[WARN]") || len(f.read(t, "calls")) != 5 {
			t.Errorf("%s reply=%q strict=%t exit %d: %s", tc.method, tc.reply, tc.strict, code, out)
		}
	}
}

func TestSmokeSharedExpiryHeight(t *testing.T) {
	f, path := newSmokeCommand(t)
	reply := `{"disabled":false,"tip_height":7,"total_utxos":3,"total_expiry_keys":1}`
	code, out := f.run(t, "testnet_smoke.sh", "getexpiryindexstats", reply,
		"--btcctl", path, "--rpcuser", "u", "--rpcpass", "p", "--strict-expiryindex")
	if code != 0 || !strings.Contains(out, "[ OK ] getexpiryindexstats") || strings.Contains(out, "[WARN]") {
		t.Errorf("exit %d: %s", code, out)
	}
}
