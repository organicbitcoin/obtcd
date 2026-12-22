// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func summarizeLabLog(spec labLog, maxLines int) labLogSummary {
	return summarizeLabLogForMode(spec, maxLines, false)
}

func writeLabFixture(t testing.TB, dir, base, text string, age int64) string {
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
	writeLabFixture(t, dir, "service.log.2", "fatal first\nwarn first\n", 20)
	writeLabFixture(t, dir, "service.log.1", "ignored\nerror older\nwarn older", 10)
	writeLabFixture(t, dir, "service.log", "error latest\nwarn latest\n", 0)
	writeLabFixture(t, dir, "empty.log", "", -10)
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
	writeLabFixture(t, dir, "old", strings.Repeat("x", 2<<20), 10)
	writeLabFixture(t, dir, "current", "fatal current\n", 0)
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

func TestLabLogNodeSeverityCodes(t *testing.T) {
	// Actual btclog tags can appear without a corresponding English keyword.
	path := writeLabFixture(t, t.TempDir(), "node.log", strings.Join([]string{
		"2026-01-01 10:11:12.123 [WRN] PEER: slow",
		"2026-01-01 10:11:13.123 [ERR] DB: unavailable",
		"[CRT] MAIN: shutdown",
		"[ERR] RPCS: Websocket receive error: unexpected EOF",
		"[INF] GRPC: loopyWriter exiting with error: transport closed by client",
		"[CRT] MAIN: fatal while transport closed by client",
		"panic: worker aborted after websocket receive error: unexpected EOF",
	}, "\n"), 0)
	s := summarizeLabLog(labLog{Path: path}, 10)
	if s.Error != "" || s.ScannedLines != 7 || s.WarningCount != 1 || s.ErrorCount != 1 || s.CriticalCount != 3 || !strings.HasPrefix(s.LastError, "panic:") {
		t.Fatalf("unexpected severity totals %+v", s)
	}
}

func TestLabOnlyDefersConfiguredLogPaths(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "service.log")
	data, err := json.Marshal(labManifest{Network: "obtctestnet", Logs: []labLog{
		{Name: "unset"}, {Name: "blank", Path: "   "}, {Name: "pending", Path: path},
	}})
	if err != nil {
		t.Fatal(err)
	}
	h := labServerForManifest(t, string(data)).routes()
	for _, spec := range []string{"", " ", "fixture"} {
		t.Setenv("OBTC_LAB_LOG_FETCH_SPEC", spec)
		w := readDashboard(h, "/logs")
		var logs []labLogSummary
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &logs) != nil || len(logs) != 3 {
			t.Fatalf("logs %d: %s", w.Code, w.Body.String())
		}
		for _, entry := range logs {
			want := entry.Log.Name == "pending" && spec == "fixture"
			if entry.Deferred != want || (entry.Error == "") != want {
				t.Errorf("spec %q, log %+v", spec, entry)
			}
		}
	}
	writeLabFixture(t, dir, "service.log", "[WRN] test\n", 0)
	if got := summarizeLabLogForMode(labLog{Path: path}, 1, true); got.Deferred || got.Error != "" || got.WarningCount != 1 {
		t.Errorf("log was not collected after publication: %+v", got)
	}
}

func TestLogSourceKinds(t *testing.T) {
	dir := t.TempDir()
	if _, err := tailFileLines(filepath.Join(dir, "gone"), 1); !os.IsNotExist(err) {
		t.Errorf("missing file: %v", err)
	}
	if _, err := tailFileLines(dir, 1); err == nil {
		t.Error("accepted a directory as a regular log file")
	}
	if _, err := readRecentLogLines(os.DevNull, 1); err == nil {
		t.Error("treated a device as an empty regular file")
	}
	path := writeLabFixture(t, dir, "current.log", "one line", 0)
	if err := os.Symlink(path, filepath.Join(dir, "alias")); err != nil {
		t.Skip(err)
	}
	lines, err := readRecentLogLines(dir, 2)
	if err != nil || !slices.Equal(lines, []string{"one line"}) {
		t.Errorf("duplicate rotated lines %v, %v", lines, err)
	}
}
