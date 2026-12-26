// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func parseConfig(args []string) (*config, error) {
	return parseFlags(args, io.Discard)
}

func run(cfg *config) error {
	return runWithOutput(cfg, io.Discard)
}

func TestExportCommand(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot.gz")
	writeTestRows(t, path, utxoRow{SnapshotHeight: 8, SnapshotHash: "abc", TxID: "01", ExpiryHeight: 146, AmountSat: 12345})
	before := readExportFile(t, path)
	var out, diagnostics bytes.Buffer
	invoke := func(code int, args ...string) {
		t.Helper()
		out.Reset()
		diagnostics.Reset()
		got := command(args, &out, &diagnostics)
		require.Equal(t, code, got, diagnostics.String())
		require.Equal(t, before, readExportFile(t, path))
		if code != 0 {
			require.Empty(t, out.String())
			require.NotEmpty(t, diagnostics.String())
		}
	}
	invoke(0, "--help")
	require.Empty(t, out.String())
	require.Contains(t, diagnostics.String(), "Usage of obtc-utxo-export")
	invoke(2, "--input="+path, "--no-preview")
	require.Contains(t, diagnostics.String(), "configuration error")

	// Retry the identical command after a blocked output directory is fixed.
	output := filepath.Join(dir, "preview directory")
	args := []string{"--network=obtcregtest", "--input=" + path, "--outdir=" + output}
	require.NoError(t, os.WriteFile(output, []byte("occupied"), 0600))
	invoke(1, args...)
	require.Contains(t, diagnostics.String(), "obtc-utxo-export:")
	require.Equal(t, "occupied", string(readExportFile(t, output)))
	require.NoError(t, os.Remove(output))
	invoke(0, args...)
	require.Empty(t, diagnostics.String())
	records, summary := previewPaths(output, 8, "abc")
	require.Equal(t, fmt.Sprintf("preview_detail=%s\npreview_summary=%s\n", records, summary), out.String())
	var detail reapPreviewSummary
	readReport(t, summary, &detail)
	checkGzipHashes(t, records, detail.DetailSHA256, detail.DetailFileSHA256)
}
