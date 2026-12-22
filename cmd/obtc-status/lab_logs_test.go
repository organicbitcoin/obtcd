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
	"time"
)

func writeLabLog(t testing.TB, dir, base, text string, age int64) string {
	t.Helper()
	p := filepath.Join(dir, base)
	if err := os.WriteFile(p, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	mod := time.Unix(1_700_000_000-age, 0)
	if err := os.Chtimes(p, mod, mod); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRecentRotatedLogs(t *testing.T) {
	dir := t.TempDir()
	writeLabLog(t, dir, "service.log.2", "fatal first\nwarn first\n", 20)
	writeLabLog(t, dir, "service.log.1", "ignored\nerror older\nwarn older", 10)
	writeLabLog(t, dir, "service.log", "error latest\nwarn latest\n", 0)
	writeLabLog(t, dir, "empty.log", "", -10)
	if err := os.Mkdir(filepath.Join(dir, "archive"), 0700); err != nil {
		t.Fatal(err)
	}
	all := []string{"fatal first", "warn first", "ignored", "error older", "warn older", "error latest", "warn latest"}
	for n := 0; n <= len(all)+1; n++ {
		lines, err := readRecentLogLines(dir, n)
		if err != nil || !slices.Equal(lines, all[max(0, len(all)-n):]) {
			t.Errorf("%d: got %q, err=%v", n, lines, err)
		}
	}
	s := summarizeLabLog(labLog{Path: dir}, 4)
	if s.Error != "" || s.ScannedLines != 4 || s.LastError != "error latest" || s.LastWarning != "warn latest" || s.CriticalCount != 0 || s.ErrorCount != 2 || s.WarningCount != 2 {
		t.Errorf("wrong summary %+v", s)
	}
}

func TestRotatedLogReadErrors(t *testing.T) {
	dir := t.TempDir()
	writeLabLog(t, dir, "old", strings.Repeat("x", 2<<20), 10)
	writeLabLog(t, dir, "current", "fatal current\n", 0)
	s := summarizeLabLogForMode(labLog{Path: dir}, 2, true)
	if s.Error == "" || s.Deferred || s.LastError != "fatal current" || s.CriticalCount != 1 || s.ScannedLines != 1 {
		t.Errorf("incomplete tail silently dropped: %+v", s)
	}
	alerts := evaluateLabAlerts(&testnetLabSnapshot{Logs: []labLogSummary{s}}, &labManifest{})
	if !hasLabAlert(alerts, "log_critical_pattern") || !hasLabAlert(alerts, "log_unavailable") {
		t.Errorf("missing partial read alerts %+v", alerts)
	}
	if s := summarizeLabLog(labLog{Path: dir}, 1); s.Error != "" || s.LastError != "fatal current" {
		t.Errorf("read past requested window: %+v", s)
	}
}
