// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/wire"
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
	tip, err := checkedTipHash(tx, indexed)
	if err != nil {
		return err
	}
	if height != indexed || hash != tip {
		return fmt.Errorf("expiry index at %d/%v, expected %d/%v", indexed, tip, height, hash)
	}
	if height == -1 {
		return checkEmptyIndexTip(tx)
	}
	return nil
}

// A partial rebuild also has a zero tip. Its temporary rows must not
// appear as a fresh genesis parent or a completed statistics snapshot.
func checkEmptyIndexTip(tx database.Tx) error {
	if tx.Metadata().Bucket(bktExpiryMeta).Get(keyRebuildWriter) != nil {
		return fmt.Errorf("expiry index rebuild in progress")
	}
	stats, err := statsForUpdate(tx)
	if err != nil {
		return err
	}
	if stats.totalUTXOs != 0 {
		return fmt.Errorf("unpublished expiry index contains %d outputs", stats.totalUTXOs)
	}
	return nil
}

// CheckReapParent avoids checking a valid transaction against a stale fork.
func (idx *ExpiryIndex) CheckReapParent(hash chainhash.Hash, height int32) error {
	return idx.db.View(func(tx database.Tx) error {
		return idx.CheckIndexTip(tx, hash, height)
	})
}

// ReapPrefixForBlock reads the parent, prefix and any disputed mappings
// from one snapshot. Ordinary scans only see rows that are still present.
func (idx *ExpiryIndex) ReapPrefixForBlock(parent chainhash.Hash, height int32,
	inputs []*wire.TxIn) ([]blockchain.ReapPrefixCandidate, error) {

	var rows []blockchain.ReapPrefixCandidate
	err := idx.db.View(func(tx database.Tx) error {
		var err error
		rows, err = idx.reapPrefixForBlock(tx, parent, height, inputs)
		return err
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (idx *ExpiryIndex) reapPrefixForBlock(tx database.Tx, parent chainhash.Hash,
	height int32, inputs []*wire.TxIn) ([]blockchain.ReapPrefixCandidate, error) {

	if idx.disabled {
		return nil, fmt.Errorf("expiry index is disabled")
	}
	if err := idx.CheckIndexTip(tx, parent, height-1); err != nil {
		return nil, err
	}
	rows, err := reapPrefixCandidates(tx, height, len(inputs))
	if err != nil {
		return nil, err
	}
	// The scan checked the returned rows. At the first disagreement,
	// check the requested input for a missing local row as well.
	for i, in := range inputs {
		if i < len(rows) && rows[i].OutPoint == in.PreviousOutPoint {
			continue
		}
		if err := checkDisputedMapping(tx, &in.PreviousOutPoint); err != nil {
			return nil, err
		}
		break
	}
	return rows, nil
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
		return ErrRebuildInterrupted
	}
	// A prospective reorg calls the index directly, outside the manager.
	// Apply the same tip checks before changing any staged mappings.
	if err := v.index.CheckIndexTip(v.tx, *block.Hash(), block.Height()); err != nil {
		return err
	}
	return v.index.DisconnectBlock(v.tx, block, spent)
}

func (v *reorgView) Attach(block *btcutil.Block) error {
	if v.index.interruptRequested() {
		return ErrRebuildInterrupted
	}
	// Blocks without REAP transactions also have to extend the staged tip.
	parent := block.MsgBlock().Header.PrevBlock
	if err := v.index.CheckIndexTip(v.tx, parent, block.Height()-1); err != nil {
		return err
	}
	// Forward indexing consumes inputs directly from the block. Only undo
	// requires a spend journal.
	if sharedutxo.Active(v.tx) {
		return v.index.applyShared(v.tx, block, nil, false, true)
	}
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

func (v *reorgView) ReapPrefixForBlock(parent chainhash.Hash, height int32,
	inputs []*wire.TxIn) ([]blockchain.ReapPrefixCandidate, error) {

	return v.index.reapPrefixForBlock(v.tx, parent, height, inputs)
}
