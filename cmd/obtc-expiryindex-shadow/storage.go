// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

const shadowMarker = ".obtc-expiryindex-shadow-v1"

// Resolve existing ancestors too, since an output directory can be new
// and its parent can be a symlink into the source database.
func resolvedPath(path string) (string, error) {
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

// validateStorage runs before opening either database or creating files.
func validateStorage(cfg *config) error {
	source, err := resolvedPath(cfg.SourceDBPath)
	if err != nil {
		return fmt.Errorf("resolve source path: %w", err)
	}
	index, err := resolvedPath(cfg.IndexDBPath)
	if err != nil {
		return fmt.Errorf("resolve shadow path: %w", err)
	}
	if containsPath(source, index) || containsPath(index, source) {
		return errors.New("source and shadow database directories must be disjoint")
	}
	if cfg.OutPath != "" {
		out, err := resolvedPath(cfg.OutPath)
		if err != nil {
			return fmt.Errorf("resolve report path: %w", err)
		}
		if containsPath(source, out) || containsPath(index, out) || containsPath(out, index) {
			return errors.New("report path must be outside both databases")
		}
		parent, err := os.Stat(filepath.Dir(cfg.OutPath))
		if err != nil {
			return fmt.Errorf("report path parent: %w", err)
		}
		if !parent.IsDir() {
			return errors.New("report path parent is not a directory")
		}
		if info, err := os.Lstat(filepath.Clean(cfg.OutPath)); err == nil {
			if !info.Mode().IsRegular() {
				return errors.New("existing report must be a regular file")
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// An existing target must have been created by this command. Rebuilding
// clears the expiry buckets in place and never removes a directory tree.
func openShadowDB(dbType, path string, net wire.BitcoinNet, reset bool) (database.DB, error) {
	entries, err := os.ReadDir(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	marker := filepath.Join(path, shadowMarker)
	if len(entries) != 0 {
		info, err := os.Lstat(marker)
		if err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
			return nil, errors.New("unrecognized shadow destination, choose an empty directory")
		}
		if !reset {
			return nil, errors.New("shadow database exists, use --reset-index to rebuild its expiry buckets")
		}
		return database.Open(dbType, path, net)
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	db, err := database.Create(dbType, path, net)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		err = f.Close()
	}
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("mark new shadow database: %w", err)
	}
	return db, nil
}

// Publish a complete result without truncating an existing file in place.
func writeReport(path string, body []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".obtc-shadow-report-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(body)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
