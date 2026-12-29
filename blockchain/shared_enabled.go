// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package blockchain

import (
	"bytes"
	"errors"
	"math"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/wire"
)

func (b *BlockChain) checkSharedInit(tx database.Tx, initialized bool) error {
	m, ok := b.indexManager.(interface {
		BindsSharedUTXO(database.DB, ReapPrefixSource) bool
	})
	if !ok || !m.BindsSharedUTXO(b.db, b.reapPrefixSource) || b.chainParams != sharedutxo.Params(tx) || b.pruneTarget == 0 {
		return errors.New("shared UTXOs require the dedicated manager, REAP source, network and pruning")
	}
	if !initialized {
		if !sharedutxo.Fresh(tx) {
			return errors.New("missing shared chain state")
		}
		return nil
	}
	v, err := dbUtxoVersion(tx)
	if err != nil {
		return err
	}
	if v != latestUtxoSetBucketVersion || tx.Metadata().Bucket(legacyUtxoSetBucketName) != nil ||
		tx.Metadata().Bucket(utxoSetBucketName).Cursor().First() {
		return errors.New("incompatible or mixed UTXO storage")
	}
	return nil
}

func readShared(tx database.Tx, op wire.OutPoint, anyIndex bool) (*UtxoEntry, error) {
	c, err := sharedutxo.Lookup(tx, op, anyIndex)
	if err != nil || c == nil {
		return nil, err
	}
	return NewUtxoEntry(wire.NewTxOut(c.Amount, c.Script), c.Height, c.Coinbase), nil
}

func walkShared(tx database.Tx, fn func(wire.OutPoint, *UtxoEntry) error) error {
	return sharedutxo.Scan(tx, 1, math.MaxInt32, func(_ int32, rows []sharedutxo.Coin) (bool, error) {
		for _, c := range rows {
			e := NewUtxoEntry(wire.NewTxOut(c.Amount, bytes.Clone(c.Script)), c.Height, c.Coinbase)
			if err := fn(c.Point, e); err != nil {
				return false, err
			}
		}
		return true, nil
	})
}

// Check retained rollback data before publishing a reopened node. The
// active suffix ends at the first pruned body. A real detach additionally
// checks each reconstructed parent against its guard in a private view.
func checkSharedRecovery(tx database.Tx, tip *blockNode, interrupt <-chan struct{}) error {
	pruned, err := tx.BeenPruned()
	if err != nil {
		return err
	}
	for node := tip; node != nil && node.height > 0; node = node.parent {
		if interruptRequested(interrupt) {
			return ErrInterruptRequested
		}
		if pruned && node != tip {
			present, err := tx.HasBlock(&node.hash)
			if err != nil {
				return err
			}
			if !present {
				return nil
			}
		}
		if err := sharedutxo.CheckGuard(tx, node.hash, nil); err != nil {
			return err
		}
		if err := checkBestMappings(tx, node.hash, node.height); err != nil {
			return err
		}
		block, err := dbFetchBlockByNode(tx, node)
		if err != nil {
			return err
		}
		if _, err := activeSpendJournal(tx, block); err != nil {
			return err
		}
	}
	return nil
}

func checkSharedGenesis(tx database.Tx) error {
	empty, err := sharedutxo.Empty(tx)
	if err != nil {
		return err
	}
	if !empty {
		return errors.New("nonempty shared UTXO store at genesis")
	}
	return nil
}

// Commit the checkpoint in the same writer as the active-chain mappings,
// spend journal, shared pages and expiry accumulator. Cache publication is
// still deferred until the outer database update succeeds.
func putSharedCheckpoint(tx database.Tx, old, tip *blockNode) error {
	base, err := readUtxoCheckpoint(tx)
	if err != nil {
		return err
	}
	if base == nil || *base != old.hash {
		return errors.New("changed shared UTXO checkpoint")
	}
	if err := checkUtxoTip(tx, tip, nil); err != nil {
		return err
	}
	return dbPutUtxoStateConsistency(tx, &tip.hash)
}
