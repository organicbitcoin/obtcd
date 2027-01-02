// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build !obtcshared || (!darwin && !linux)

package expiryindex

import (
	"errors"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// Unreachable when sharedutxo.Active is a constant false.
var errNoShared = errors.New("shared storage unavailable")

type sharedQueryCache struct{}

func (*sharedQueryCache) read(database.DB, int32, int) ([]blockchain.ReapPrefixCandidate, error) {
	return nil, errNoShared
}

func (*ExpiryIndex) applyShared(database.Tx, *btcutil.Block, []blockchain.SpentTxOut, bool, bool) error {
	return errNoShared
}
func (*ExpiryIndex) auditShared(database.Tx) (ExpiryIndexStats, error) {
	return ExpiryIndexStats{}, errNoShared
}
func sharedAccumulator(database.Tx) (*MuHash, error)                   { return nil, errNoShared }
func checkSharedPresence(database.Tx, persistedIndexStats, bool) error { return errNoShared }
func checkSharedDispute(database.Tx, *wire.OutPoint) error             { return errNoShared }
func sharedPrefix(database.Tx, int32, int) ([]blockchain.ReapPrefixCandidate, error) {
	return nil, errNoShared
}
func (*sharedQueryCache) scanRPC(database.Tx, uint64, uint64, int, *wire.OutPoint, func(database.Tx, ExpiringUTXO, *int64) error) (bool, func(), error) {
	return false, nil, errNoShared
}

func sharedTipHeight(database.Tx) (int32, error) { return 0, errNoShared }
func sharedSnapshot(database.Tx) (AccumulatorSnapshot, error) {
	return AccumulatorSnapshot{}, errNoShared
}
