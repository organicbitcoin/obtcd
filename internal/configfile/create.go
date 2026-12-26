// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

// Package configfile publishes first-run configuration files.
package configfile

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// Create makes a complete file visible under path only after a successful
// write, sync and close. A concurrent startup or an operator may have
// created the configuration in the meantime, so never replace it.
func Create(path string, write func(io.Writer) error) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".config-*")
	if err != nil {
		return err
	}
	defer func() {
		if removeErr := os.Remove(f.Name()); removeErr != nil {
			err = errors.Join(err, removeErr)
		}
	}()

	err = write(f)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	// Unlike Rename, Link fails if the destination already exists.
	return os.Link(f.Name(), path)
}
