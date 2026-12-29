// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package ffldb

import (
	"errors"

	"github.com/btcsuite/btcd/database"
)

// FlushOnCommit requests the existing block-file sync and direct LevelDB
// commit for this writer only. A successful shared checkpoint must survive
// a process exit without relying on Close or the next cache flush. Merely
// requesting this does not change the cache or commit a speculative view.
func FlushOnCommit(tx database.Tx) error {
	writer, ok := tx.(*transaction)
	if !ok || !writer.writable {
		return errors.New("shared checkpoint requires writable ffldb transaction")
	}
	if err := writer.checkClosed(); err != nil {
		return err
	}
	writer.flushOnCommit = true
	return nil
}
