// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package pathutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOverlap(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	resolve := func(path string) string {
		t.Helper()
		value, err := Resolve(path)
		require.NoError(t, err)
		require.True(t, filepath.IsAbs(value))
		return value
	}
	db := resolve(filepath.Join(root, "data", "blocks_ffldb"))
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"data", true},
		{filepath.Join("data", "blocks_ffldb"), true},
		{filepath.Join("data", "blocks_ffldb", "metadata", "CURRENT"), true},
		{filepath.Join("data", "blocks_ffldb.backup"), false},
		{filepath.Join("data", "trace"), false},
	} {
		other := resolve(tc.path)
		require.Equal(t, tc.want, Overlap(db, other), tc.path)
		require.Equal(t, tc.want, Overlap(other, db), tc.path)
	}
	require.NoError(t, os.WriteFile("original", []byte("data"), 0600))
	require.NoError(t, os.Link("original", "alias"))
	require.True(t, Overlap(resolve("original"), resolve("alias")))
	require.NoError(t, os.Symlink("missing", "unresolved"))
	_, err := Resolve("unresolved")
	require.Error(t, err)
}
