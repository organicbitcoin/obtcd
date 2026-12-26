// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

// Package pathutil compares filesystem locations used by the node and
// offline tools before they create files or open a database.
package pathutil

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Resolve returns an absolute path with existing symlinks resolved.
// New files and their parents may not have been created yet. A dangling
// symlink cannot be resolved and is reported as an error.
func Resolve(path string) (string, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var suffix string
	for {
		_, err := os.Lstat(p)
		if err == nil {
			real, err := filepath.EvalSymlinks(p)
			if err != nil {
				return "", err
			}
			return filepath.Join(real, suffix), nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(p) == p {
			return "", err
		}
		suffix = filepath.Join(filepath.Base(p), suffix)
		p = filepath.Dir(p)
	}
}

func containsPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	// Paths with different spelling can denote the same directory on a
	// case-insensitive filesystem.
	root, err := os.Stat(parent)
	if err != nil {
		return false
	}
	for p := child; ; p = filepath.Dir(p) {
		if info, err := os.Stat(p); err == nil && os.SameFile(root, info) {
			return true
		}
		if p == filepath.Dir(p) {
			return false
		}
	}
}

// Overlap reports whether two resolved paths refer to the same location
// or either path contains the other.
func Overlap(a, b string) bool {
	return containsPath(a, b) || containsPath(b, a)
}
