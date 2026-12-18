// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package reapscan

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// CheckOutput prevents using the source snapshot as its own report, even
// through another link to the same file.
func CheckOutput(input, output string) error {
	src, err := os.Stat(input)
	if err != nil {
		return err
	}
	dest, err := os.Stat(output)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if os.SameFile(src, dest) {
		return errors.New("output would replace input snapshot")
	}
	if !dest.Mode().IsRegular() {
		return errors.New("report output must be a regular file")
	}
	return nil
}

// WriteJSON publishes a complete private report via a same-directory rename.
func WriteJSON(path string, value any) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".reap-report-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := errors.Join(enc.Encode(value), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
