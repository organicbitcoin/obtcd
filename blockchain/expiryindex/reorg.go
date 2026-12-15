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

// CheckIndexTip verifies the private index records against the manager or
// the active chain in the caller's transaction. A mismatch is a local error.
func (idx *ExpiryIndex) CheckIndexTip(tx database.Tx, hash chainhash.Hash, height int32) error {
	indexed, err := checkedTipHeight(tx)
	if err != nil {
		return err
	}
	tip, err := dbGetAccumulatorTipHash(tx)
	if err != nil {
		return err
	}
	if height != indexed || hash != tip {
		return fmt.Errorf("expiry index at %d/%v, expected %d/%v", indexed, tip, height, hash)
	}
	return nil
}

// CheckReapParent avoids checking a valid transaction against a stale fork.
func (idx *ExpiryIndex) CheckReapParent(hash chainhash.Hash, height int32) error {
	return idx.db.View(func(tx database.Tx) error {
		return idx.CheckIndexTip(tx, hash, height)
	})
}

// NewReorgView isolates the in-memory tip as well as the database writes.
// The caller owns tx and always rolls it back.
func (idx *ExpiryIndex) NewReorgView(tx database.Tx, hash chainhash.Hash, height int32) (blockchain.ExpiryReorgView, error) {
	if err := idx.CheckIndexTip(tx, hash, height); err != nil {
		return nil, err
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
	return checkedTipHeight(v.tx)
}

func (v *reorgView) CheckReapParent(hash chainhash.Hash, height int32) error {
	return v.index.CheckIndexTip(v.tx, hash, height)
}

func (v *reorgView) ReapPrefixCandidates(height int32, limit int) ([]blockchain.ReapPrefixCandidate, error) {
	return reapPrefixCandidates(v.tx, height, limit)
}
