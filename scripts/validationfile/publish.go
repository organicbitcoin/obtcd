// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Package validationfile publishes reports, checkpoints and block files
// for the validation commands. It lives in the node module so both go run
// from the repository root and builds in scripts/validation can use it.
package validationfile

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/btcsuite/btcd/internal/pathutil"
)

// WriteJSON formats a complete JSON document before replacing the old one.
func WriteJSON(path string, value any) error {
	return publish(path, false, func(w io.Writer) error {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(value)
	})
}

// WriteCache publishes a replaceable block without following links or
// forcing a disk sync per block. Cache reads must validate their inputs.
func WriteCache(path string, write func(io.Writer) error) error {
	return publish(path, true, write)
}

// Use private files in the destination directory. Only explicit report
// and checkpoint paths may follow a symlink to a regular file.
func publish(path string, cache bool, write func(io.Writer) error) error {
	info, err := os.Lstat(path)
	if !cache && err == nil && info.Mode()&os.ModeSymlink != 0 {
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
		info, err = os.Stat(path)
	}
	switch {
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return err
	case err == nil && !info.Mode().IsRegular():
		return fmt.Errorf("output %q must be a regular file", path)
	case err == nil && info.Mode().Perm()&0222 == 0:
		return fmt.Errorf("output %q is read-only", path)
	}

	f, err := os.CreateTemp(filepath.Dir(path), ".obtc-validation-*")
	if err != nil {
		return err
	}
	err = write(f)
	if err == nil && !cache {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		err = pathutil.ReplaceFile(f.Name(), path)
	}
	if err != nil {
		if cleanupErr := os.Remove(f.Name()); !errors.Is(cleanupErr, os.ErrNotExist) {
			err = errors.Join(err, cleanupErr)
		}
	}
	return err
}
