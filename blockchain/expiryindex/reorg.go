// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
)

type reorgView struct {
	index ExpiryIndex
	tx    database.Tx
}

// NewReorgView isolates the in-memory tip as well as the database writes.
// The caller owns tx and always rolls it back. A stale local index is an
// operational error, not evidence that a replacement block is invalid.
func (idx *ExpiryIndex) NewReorgView(tx database.Tx, hash chainhash.Hash, height int32) (blockchain.ExpiryReorgView, error) {
	indexed, err := dbGetTipHeightIndexed(tx)
	if err != nil {
		return nil, err
	}
	tip, err := dbGetAccumulatorTipHash(tx)
	if err != nil {
		return nil, err
	}
	if height != indexed || hash != tip {
		return nil, fmt.Errorf("cannot verify expiry reorganization: index at %d/%v, chain at %d/%v", indexed, tip, height, hash)
	}
	return &reorgView{index: *idx, tx: tx}, nil
}

func (v *reorgView) Detach(block *btcutil.Block, spent []blockchain.SpentTxOut) error {
	if v.index.interruptRequested() {
		return errRebuildInterrupted
	}
	return v.index.DisconnectBlock(v.tx, block, spent)
}

func (v *reorgView) Attach(block *btcutil.Block) error {
	if v.index.interruptRequested() {
		return errRebuildInterrupted
	}
	// Forward indexing consumes inputs directly from the block. Only undo
	// requires a spend journal.
	return v.index.ConnectBlock(v.tx, block, nil)
}

func (v *reorgView) ReapPrefixTipHeight() (int32, error) {
	return dbGetTipHeightIndexed(v.tx)
}

func (v *reorgView) ReapPrefixCandidates(height int32, limit int) ([]blockchain.ReapPrefixCandidate, error) {
	return reapPrefixCandidates(v.tx, height, limit)
}
