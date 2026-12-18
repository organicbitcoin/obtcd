// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package rehearsal

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestDBNets(t *testing.T) {
	for name, want := range map[string]wire.BitcoinNet{
		"mainnet": wire.MainNet, " MAIN ": wire.MainNet, "testnet": wire.TestNet3,
		"testnet3": wire.TestNet3, "testnet4": wire.TestNet4, "regtest": wire.TestNet,
		"regression": wire.TestNet, "simnet": wire.SimNet,
	} {
		got, err := DBNet(name)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	_, err := DBNet("unknown")
	require.Error(t, err)
}

type testWriter struct{ err error }

func (w testWriter) Write([]byte) (int, error) { return 0, w.err }

func TestReportPublication(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "check.json")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0600))
	var stdout bytes.Buffer
	require.Error(t, Publish(path, math.Inf(1), &stdout))
	require.Error(t, Publish(filepath.Join(dir, "missing", "test.json"), 1, &stdout))
	blocked := filepath.Join(dir, "subdir")
	require.NoError(t, os.Mkdir(blocked, 0700))
	require.Error(t, Publish(blocked, 1, &stdout))
	require.Empty(t, stdout.String())
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "original", string(b))
	require.NoError(t, Publish(path, map[string]bool{"checked": true}, &stdout))
	b, err = os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, json.Valid(b))
	require.Equal(t, stdout.Bytes(), b)
	require.Equal(t, byte('\n'), b[len(b)-1])
	info, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.Zero(t, info.Mode().Perm()&0077)
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.ErrorIs(t, Publish("", 1, testWriter{}), io.ErrShortWrite)
	boom := errors.New("output failed")
	require.ErrorIs(t, Publish("", 1, testWriter{boom}), boom)
}

func TestStoragePaths(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	index := filepath.Join(dir, "index")
	report := filepath.Join(dir, "report")
	require.NoError(t, os.Mkdir(source, 0700))
	require.NoError(t, ValidateStorage(source, "", ""))
	require.NoError(t, ValidateStorage(source, index, report))
	require.NoError(t, os.WriteFile(report, []byte("data"), 0600))
	require.NoError(t, ValidateStorage(source, index, report))
	require.Error(t, ValidateStorage(source, index, filepath.Join(report, "out")))
	require.Error(t, ValidateStorage(source, index, filepath.Join(dir, "missing", "out")))
	require.Error(t, ValidateStorage(source, source, report))
	require.Error(t, ValidateStorage(source, filepath.Join(source, "child"), report))
	require.Error(t, ValidateStorage(source, "", filepath.Join(source, "out")))
	require.Error(t, ValidateStorage(source, index, filepath.Join(index, "out")))
	require.Error(t, ValidateStorage(source, index, dir))
	require.Error(t, ValidateStorage(source, index, index))
	outside := filepath.Join(dir, "outside")
	require.NoError(t, os.Mkdir(outside, 0700))
	require.Error(t, ValidateStorage(source, "", outside))
	if link := filepath.Join(dir, "alias"); os.Symlink(source, link) == nil {
		require.Error(t, ValidateStorage(source, link, report))
		require.Error(t, ValidateStorage(source, "", filepath.Join(link, "out")))
	}
	broken := filepath.Join(dir, "broken")
	if os.Symlink(filepath.Join(dir, "missing"), broken) == nil {
		require.Error(t, ValidateStorage(source, index, broken))
		require.Error(t, ValidateStorage(broken, index, report))
		require.Error(t, ValidateStorage(source, broken, report))
	}
}
