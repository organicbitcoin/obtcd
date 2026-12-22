// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Extract only the manifest writer. Starting or resuming a devnet is
// deliberately outside the scope of this filesystem test.
func TestDevnetManifestPublication(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses Bash and POSIX file modes")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("manifest writer requires python3")
	}
	raw, err := os.ReadFile("../devnet-up.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, body, ok := strings.Cut(string(raw), "\nwrite_manifest() {\n")
	if !ok {
		t.Fatal("missing write_manifest")
	}
	body, _, ok = strings.Cut(body, "\nPY\n}")
	if !ok {
		t.Fatal("missing end of manifest writer")
	}
	script := "set -eu\nwrite_manifest() {\n" + body + "\nPY\n}\nwrite_manifest\n"
	for _, tc := range []string{"new", "replace", "failure"} {
		t.Run(tc, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "data dir")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "manifest.json")
			previous := filepath.Join(dir, "previous")
			const initial = `{"generation":"previous"}`
			if tc != "new" {
				if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(path, previous); err != nil {
					t.Fatal(err)
				}
			}
			source := "umask 027\n" + script
			if tc == "failure" {
				source = `python3() {
 command python3 -c '
import json, sys
def interrupted(payload, out, **kw):
    out.write("{")
    raise OSError("interrupted publication")
json.dump = interrupted
exec(sys.stdin.read())
'
}
` + source
			}
			cmd := exec.Command("bash", "-c", source)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "DEVNET_NODE_COUNT=3", "DEVNET_RPC_BASE_PORT=18556", "DEVNET_P2P_BASE_PORT=19555", "NETWORK=obtcregtest", "DATA_DIR=" + dir, "MANIFEST_FILE=" + path}
			out, err := cmd.CombinedOutput()
			if tc == "failure" {
				if err == nil || !strings.Contains(string(out), "interrupted publication") {
					t.Fatalf("expected simulated write failure: %v %s", err, out)
				}
			} else if err != nil {
				t.Fatalf("%v %s", err, out)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc == "failure" {
				if string(data) != initial {
					t.Errorf("last good manifest replaced with %q", data)
				}
			} else {
				var m struct {
					Network string `json:"network"`
					Nodes   []struct {
						Name string `json:"name"`
						RPC  string `json:"rpc_server"`
						Role string `json:"role"`
					} `json:"nodes"`
				}
				if err := json.Unmarshal(data, &m); err != nil || m.Network != "obtcregtest" || len(m.Nodes) != 3 || m.Nodes[2].Name != "node3" || m.Nodes[1].RPC != "127.0.0.1:18557" || m.Nodes[0].Role != "miner" {
					t.Errorf("bad manifest: %v %s", err, data)
				}
			}
			mode := os.FileMode(0640)
			if tc != "new" {
				mode = 0600
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != mode {
				t.Errorf("wrong mode: %v %v", info, err)
			}
			want := 1
			if tc != "new" {
				want++
				old, err := os.ReadFile(previous)
				if err != nil || string(old) != initial {
					t.Errorf("modified a reader's previous version, err=%v", err)
				}
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != want {
				t.Errorf("unexpected publication files %v, %v", entries, err)
			}
		})
	}
}
