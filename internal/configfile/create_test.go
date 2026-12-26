// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package configfile

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCreateRetry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "node.conf")
	want := errors.New("sample read failed")
	err := Create(path, func(w io.Writer) error {
		_, err := io.WriteString(w, "partial")
		if err != nil {
			return err
		}
		return want
	})
	require.ErrorIs(t, err, want)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)

	// Hold one writer between lines while a second startup finishes.
	partial, resume := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Create(path, func(w io.Writer) error {
			if _, err := io.WriteString(w, "maxpeers="); err != nil {
				return err
			}
			close(partial)
			<-resume
			_, err := io.WriteString(w, "3\n")
			return err
		})
	}()
	select {
	case <-partial:
	case err := <-done:
		t.Fatalf("first writer stopped early: %v", err)
	}
	_, statErr := os.Stat(path)
	err = Create(path, func(w io.Writer) error {
		_, err := io.WriteString(w, "maxpeers=4\n")
		return err
	})
	close(resume)
	late := <-done
	require.ErrorIs(t, statErr, os.ErrNotExist)
	require.NoError(t, err)
	require.ErrorIs(t, late, os.ErrExist)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "maxpeers=4\n", string(got))
	files, err = os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
}
