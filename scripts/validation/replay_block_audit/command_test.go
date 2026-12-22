// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditChild(t *testing.T) {
	if os.Getenv("OBTC_REPLAY_CHILD") != "yes" {
		return
	}
	os.Args = append([]string{"replay_block_audit"}, os.Args[3:]...)
	main()
	os.Exit(0)
}

func auditCommand(t *testing.T, args ...string) (string, int) {
	t.Helper()
	argv := append([]string{"-test.run=^TestAuditChild$", "--"}, args...)
	cmd := exec.Command(os.Args[0], argv...)
	cmd.Env = append(os.Environ(), "OBTC_REPLAY_CHILD=yes")
	data, err := cmd.CombinedOutput()
	if err == nil {
		return string(data), 0
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return string(data), exit.ExitCode()
}

func TestIssueLimitDoesNotChangeStatus(t *testing.T) {
	cfg := cachedGenesis(t)
	storeBlock(t, cfg, 1, emptyBlock(*testNet.GenesisHash))
	output := filepath.Join(t.TempDir(), "report.json")
	for _, limit := range []string{"0", "1"} {
		text, code := auditCommand(t, "-offline", "-block-cache-dir="+cfg.BlockCacheDir,
			"-max-issues="+limit, "-output="+output)
		if code != 1 || !strings.Contains(text, "status=fail") || strings.Contains(text, "status=pass") ||
			strings.Contains(text, "first_issues:") != (limit == "1") {
			t.Errorf("limit %s: exit %d: %s", limit, code, text)
		}
		data, err := os.ReadFile(output)
		if err != nil {
			t.Fatal(err)
		}
		var r auditReport
		if err := json.Unmarshal(data, &r); err != nil {
			t.Fatal(err)
		}
		if r.Summary.IssueCount != 1 || r.Summary.ConsensusIssueCount != 1 || r.Summary.AuditedBlocks != 2 ||
			(len(r.FirstIssues) == 0) != (limit == "0") {
			t.Errorf("limit %s: %+v", limit, r)
		}
	}
}

func TestGenesisSuccessStatus(t *testing.T) {
	cfg := cachedGenesis(t)
	text, code := auditCommand(t, "-offline", "-block-cache-dir="+cfg.BlockCacheDir, "-max-issues=0")
	if code != 0 || !strings.Contains(text, "status=pass") || !strings.Contains(text, "audited_blocks=1") ||
		strings.Contains(text, "status=fail") || strings.Contains(text, "first_issues:") {
		t.Fatalf("exit %d: %s", code, text)
	}
}
