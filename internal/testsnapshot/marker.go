// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

// Package testsnapshot reserves a test database marker. Standard nodes
// refuse this store rather than advance just one of its two expiry indexes.
package testsnapshot

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/btcsuite/btcd/database"
)

const markerName = "obtc-test-snapshot-v1"

// CheckPath prevents an ordinary node from opening or recreating a
// managed directory, even when its database is incomplete.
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

var errManaged = errors.New("test snapshot database requires the experimental build and its original pin")

// CheckUnmanaged also protects a database copied without its outer marker.
func CheckUnmanaged(tx database.Tx) error {
	if tx.Metadata().Get([]byte(markerName)) != nil {
		return errManaged
	}
	return nil
}
