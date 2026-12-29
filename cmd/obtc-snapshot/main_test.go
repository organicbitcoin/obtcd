// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package main

import (
	"bytes"
	"context"
	"flag"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSnapshotCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing")
	for _, args := range [][]string{
		{}, {"install"}, {"state"}, {"pack", "--network", "obtcmainnet", "--out", path},
		{"verify", "--network", "obtctestnet", "--pin", "not-a-pin"},
		{"verify", "--network", "obtcregtest", "--db", path},
		{"state", "--network", "obtctestnet", "--height", "-1"},
		{"state", "--network", "obtctestnet", "--height", "2147483648"},
		{"state", "--network", "obtctestnet", "--db", path},
		{"pack", "--network", "obtcregtest", "--out", path},
		{"pack", "--network", "obtctestnet", "--db", path, "extra"},
		{"verify", "--network", "obtctestnet", "--pin", "1:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "--source", path},
	} {
		var output, diagnostics bytes.Buffer
		err := run(context.Background(), args, &output, &diagnostics)
		require.Error(t, err, args)
		require.Empty(t, output.Bytes())
		require.NoFileExists(t, path)
	}
	for _, op := range []string{"pack", "verify", "state"} {
		var output, diagnostics bytes.Buffer
		err := run(context.Background(), []string{op, "--help"}, &output, &diagnostics)
		require.ErrorIs(t, err, flag.ErrHelp)
		require.Contains(t, diagnostics.String(), "-network")
		require.Empty(t, output.Bytes())
	}
}
