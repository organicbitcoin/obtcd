// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package outputfile

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

type testFile struct {
	syncErr, closeErr error
	calls             []string
}

func (f *testFile) Sync() error {
	f.calls = append(f.calls, "sync")
	return f.syncErr
}

func (f *testFile) Close() error {
	f.calls = append(f.calls, "close")
	return f.closeErr
}

func TestFinishOutputFile(t *testing.T) {
	write, sync, closeErr := errors.New("write"), errors.New("sync"), errors.New("close")
	for _, tc := range []struct {
		name               string
		write, sync, close error
	}{
		{"success", nil, nil, nil},
		{"late failure", nil, sync, nil},
		{"close", nil, nil, closeErr},
		{"both", nil, sync, closeErr},
		{"write and close", write, sync, closeErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &testFile{syncErr: tc.sync, closeErr: tc.close}
			err := Finish(f, tc.write)
			if tc.write != nil {
				require.Equal(t, []string{"close"}, f.calls)
			} else {
				require.Equal(t, []string{"sync", "close"}, f.calls)
			}
			require.Equal(t, tc.write != nil, errors.Is(err, write))
			require.Equal(t, tc.write == nil && tc.sync != nil, errors.Is(err, sync))
			require.Equal(t, tc.close != nil, errors.Is(err, closeErr))
			require.Equal(t, tc.name == "success", err == nil)
		})
	}
}

func TestPublishReportRetry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot.json")
	require.NoError(t, os.WriteFile(path, []byte("prior"), 0600))
	err := Publish(path, func(w io.Writer) error {
		_, err := w.Write([]byte("next"))
		require.NoError(t, err)
		return w.(*os.File).Close()
	})
	require.ErrorIs(t, err, os.ErrClosed)
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "prior", string(body))
	write := func(w io.Writer) error {
		_, err := io.WriteString(w, "next")
		return err
	}
	require.Error(t, Publish(filepath.Join(path, "missing"), write))
	require.Error(t, Publish(dir, write))
	require.NoError(t, Publish(path, write))
	body, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "next", string(body))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}
