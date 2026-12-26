// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

// Package outputfile stages private files for offline node tools.
package outputfile

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/btcsuite/btcd/internal/pathutil"
)

// Finish reports delayed write errors before the caller publishes a file.
// It always closes the file, including after an earlier encoding failure.
func Finish(f interface {
	Sync() error
	Close() error
}, writeErr error) error {
	if writeErr == nil {
		writeErr = f.Sync()
	}
	return errors.Join(writeErr, f.Close())
}

// Publish replaces the named report only after the private copy is complete.
func Publish(path string, write func(io.Writer) error) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".obtc-report-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := Finish(f, write(f)); err != nil {
		return err
	}
	return pathutil.ReplaceFile(f.Name(), path)
}
