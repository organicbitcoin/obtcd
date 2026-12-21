// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package validationfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Resolve follows existing symlinks, including in the parent of an output
// directory that has yet to be created. A dangling symlink is an error.
func Resolve(path string) (string, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var suffix string
	for {
		_, err := os.Lstat(p)
		if err == nil {
			resolved, err := filepath.EvalSymlinks(p)
			if err != nil {
				return "", err
			}
			return filepath.Join(resolved, suffix), nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(p) == p {
			return "", err
		}
		suffix = filepath.Join(filepath.Base(p), suffix)
		p = filepath.Dir(p)
	}
}

// CheckDistinct rejects aliases among optional input and output files.
// Empty names denote flags that were not supplied.
func CheckDistinct(paths ...string) error {
	type file struct {
		path     string
		resolved string
		info     os.FileInfo
	}
	var files []file
	for _, path := range paths {
		if path == "" {
			continue
		}
		resolved, err := Resolve(path)
		if err != nil {
			return err
		}
		info, err := os.Stat(resolved)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, other := range files {
			if other.resolved == resolved || (info != nil && other.info != nil && os.SameFile(info, other.info)) {
				return fmt.Errorf("%q and %q must be distinct files", other.path, path)
			}
		}
		files = append(files, file{path, resolved, info})
	}
	return nil
}
