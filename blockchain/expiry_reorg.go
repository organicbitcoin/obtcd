// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"container/list"
	"errors"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
)

// ExpiryReorgView tracks a prospective fork in a rollback-only database
// transaction. Prefix queries must see earlier changes in that transaction.
type ExpiryReorgView interface {
	ReapPrefixSource
	Detach(*btcutil.Block, []SpentTxOut) error
	Attach(*btcutil.Block) error
}

// The node's always-on expiry index supplies this view even when the scan
// RPCs are disabled. Non-OBTC chains need no expiry state.
type expiryReorgSource interface {
	NewReorgView(database.Tx, chainhash.Hash, int32) (ExpiryReorgView, error)
}

// rejectReorg marks the offending block and its descendants. A database or
// interruption error is local and must not invalidate a branch.
func (b *BlockChain) rejectReorg(e *list.Element, err error) error {
	if _, ok := err.(RuleError); !ok {
		return err
	}
	flag := statusValidateFailed
	for ; e != nil; e = e.Next() {
		node := e.Value.(*blockNode)
		b.index.UnsetStatusFlags(node, statusValid)
		b.index.SetStatusFlags(node, flag)
		flag = statusInvalidAncestor
	}
	return err
}

// verifyExpiryReorg runs only after normal block and UTXO checks, under the
// chain write lock. In particular, do not release an old block, notify a
// subscriber, or advance any live index while checking a prospective branch.
func (b *BlockChain) verifyExpiryReorg(detach, attach []*btcutil.Block,
	spent [][]SpentTxOut, nodes *list.List) (err error) {

	source, ok := b.reapPrefixSource.(expiryReorgSource)
	if !ok || (len(detach) == 0 && len(attach) == 0) {
		return nil
	}

	tx, err := b.db.Begin(true)
	if err != nil {
		return err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil {
			// A temporary view failure must not mask a terminal
			// database error while discarding the prospective fork.
			err = errors.Join(err, rollbackErr)
		}
	}()
	tip := b.bestChain.Tip()
	view, err := source.NewReorgView(tx, tip.hash, tip.height)
	if err != nil {
		return err
	}
	for i, block := range detach {
		if err := view.Detach(block, spent[i]); err != nil {
			return err
		}
	}
	e := nodes.Front()
	for _, block := range attach {
		if err := checkReapGlobalPrefix(block, block.Height(), view, b.chainParams); err != nil {
			return b.rejectReorg(e, err)
		}
		if err := view.Attach(block); err != nil {
			return b.rejectReorg(e, err)
		}
		e = e.Next()
	}
	return nil
}
