// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package reapscan

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSnapshotRead(t *testing.T) {
	input := snapshotFile(t, []Row{sampleRow(0, 0), sampleRow(8, math.MaxInt64)})
	meta, err := Read(input, nil)
	require.NoError(t, err)
	contents, err := os.ReadFile(input)
	require.NoError(t, err)
	require.Equal(t, Metadata{Height: 3, Hash: "tag", Rows: 2, AmountSat: math.MaxInt64,
		FileSHA256: fmt.Sprintf("%x", sha256.Sum256(contents))}, meta)
	failure := errors.New("visitor stopped")
	_, err = Read(input, func(Row) error { return failure })
	require.ErrorIs(t, err, failure)
	dir := t.TempDir()
	_, err = Read(filepath.Join(dir, "missing"), nil)
	require.ErrorIs(t, err, os.ErrNotExist)
	path := filepath.Join(dir, "damaged")
	data, err := os.ReadFile(input)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data[:len(data)-1], 0600))
	_, err = Read(path, nil)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.NoError(t, os.WriteFile(path, []byte("plain text"), 0600))
	_, err = Read(path, nil)
	require.Error(t, err)
	other := sampleRow(4, 5)
	other.SnapshotHash = "other"
	for _, rows := range [][]Row{
		{{SnapshotHeight: 3}},
		{sampleRow(1, -1)},
		{sampleRow(math.MaxUint64, 1)},
		{sampleRow(2, math.MaxInt64), sampleRow(3, 1)},
		{sampleRow(2, 1), other},
	} {
		_, err = Read(snapshotFile(t, rows), nil)
		require.Error(t, err)
	}
}

func TestReportPublishing(t *testing.T) {
	dir := t.TempDir()
	input := snapshotFile(t, []Row{sampleRow(2, 1)})
	path := filepath.Join(dir, "summary")
	require.Error(t, CheckOutput(input, input))
	require.Error(t, CheckOutput(input, dir))
	require.Error(t, CheckOutput(path, input))
	require.NoError(t, CheckOutput(input, path))
	require.NoError(t, os.WriteFile(path, []byte("existing"), 0644))
	require.NoError(t, CheckOutput(input, path))
	require.Error(t, WriteJSON(path, math.Inf(1)))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "existing", string(data))
	require.Error(t, WriteJSON(filepath.Join(path, "bad"), 1))
	require.Error(t, WriteJSON(dir, 1))
	require.NoError(t, WriteJSON(path, []int{1, 2}))
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	require.JSONEq(t, "[1,2]", string(data))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Zero(t, info.Mode().Perm()&0077)
		link := filepath.Join(dir, "alias")
		require.NoError(t, os.Symlink(input, link))
		require.Error(t, CheckOutput(input, link))
	}
}
