// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/btcsuite/btcd/cmd/internal/rehearsal"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

const shadowMarker = ".obtc-expiryindex-shadow-v1"

func validateStorage(cfg *config) error {
	return rehearsal.ValidateStorage(cfg.SourceDBPath, cfg.IndexDBPath, cfg.OutPath)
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
