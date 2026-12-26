// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package addrmgr

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// Keep a reader open beyond the retry budget. The node must report the
// failed save, preserve the old file, and allow a later save to succeed.
func TestPeerSnapshotOpenReader(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, PeersFileName)
	require.NoError(t, os.WriteFile(path, []byte("previous"), 0600))
	name, err := windows.UTF16PtrFromString(path)
	require.NoError(t, err)
	reader, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	require.NoError(t, err)

	calls := 0
	save := func() error {
		return writePeerFile(path, func(w io.Writer) error {
			calls++
			_, err := io.WriteString(w, "current")
			return err
		})
	}
	err = save()
	require.NoError(t, windows.CloseHandle(reader))
	var rename *os.LinkError
	require.ErrorAs(t, err, &rename)
	require.Equal(t, "rename", rename.Op)
	require.Equal(t, 1, calls)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "previous", string(got))
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)

	require.NoError(t, save())
	require.Equal(t, 2, calls)
	got, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "current", string(got))
}
