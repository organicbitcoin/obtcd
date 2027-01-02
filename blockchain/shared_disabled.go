// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build !obtcshared || (!darwin && !linux)

package blockchain

import (
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// Unreachable when sharedutxo.Active is a constant false.
func (*BlockChain) checkSharedInit(database.Tx, bool) error {
	return AssertError("shared storage unavailable")
}
func readShared(database.Tx, wire.OutPoint, bool) (*UtxoEntry, error) {
	return nil, AssertError("shared storage unavailable")
}
func walkShared(database.Tx, func(wire.OutPoint, *UtxoEntry) error) error {
	return AssertError("shared storage unavailable")
}
func checkSharedRecovery(database.Tx, *blockNode, <-chan struct{}) error {
	return AssertError("shared storage unavailable")
}
func checkSharedGenesis(database.Tx) error { return AssertError("shared storage unavailable") }
func putSharedCheckpoint(database.Tx, *blockNode, *blockNode) error {
	return AssertError("shared storage unavailable")
}
