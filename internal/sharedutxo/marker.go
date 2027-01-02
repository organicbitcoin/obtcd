// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

// Package sharedutxo reserves a separate database format for a test-only
// shared UTXO and expiry store. Ordinary nodes cannot use its empty legacy
// UTXO bucket as the active state.
package sharedutxo

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/btcsuite/btcd/database"
)

const markerName = "obtc-test-shared-v1"

var (
	coinsName  = []byte("shared-coins-by-height-v1")
	routesName = []byte("shared-heights-by-tx-prefix-v1")
	guardName  = []byte("shared-undo-guards-v1")
	errManaged = errors.New("shared test database requires the experimental build and --sharedutxo")
)

// CheckPath is called before ordinary creation, open or removal.
func CheckPath(path string) error {
	_, err := os.Lstat(filepath.Join(path, markerName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return errManaged
}

// CheckAccess also rejects an unwrapped copy with its outer marker removed.
func CheckAccess(tx database.Tx) error {
	if Active(tx) {
		return nil
	}
	meta := tx.Metadata()
	if meta.Get([]byte(markerName)) != nil || meta.Bucket(coinsName) != nil ||
		meta.Bucket(routesName) != nil || meta.Bucket(guardName) != nil {
		return errManaged
	}
	return nil
}
