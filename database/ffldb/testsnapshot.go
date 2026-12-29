// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package ffldb

import (
	"errors"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// MarkTestSnapshotPruned marks a fresh test snapshot with a missing prefix.
// Its first file is number zero, so the file numbering alone cannot tell
// an archival node that historical block data is unavailable.
func MarkTestSnapshotPruned(tx database.Tx) error {
	t, ok := tx.(*transaction)
	if !ok || (t.db.store.network != wire.ObtcTestNet && t.db.store.network != wire.ObtcRegNet) {
		return errors.New("expected a test-network ffldb transaction")
	}
	return tx.Metadata().Put(prunedKeyName, []byte{1})
}
