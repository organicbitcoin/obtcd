// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package expiryindex

import (
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
)

// TestSnapshotRoot reads the v6 result inside the caller's block transaction.
// A separate DB.View would still see the previous best tip here.
func (idx *ExpiryIndex) TestSnapshotRoot(tx database.Tx, hash chainhash.Hash, height int32) ([32]byte, error) {
	if err := idx.CheckIndexTip(tx, hash, height); err != nil {
		return [32]byte{}, err
	}
	mh, err := dbGetAccumulatorState(tx)
	if err != nil {
		return [32]byte{}, err
	}
	return mh.Digest(), nil
}
