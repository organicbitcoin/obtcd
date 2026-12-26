// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package indexers

import (
	"bytes"
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
)

// Chain.BlockByHash only sees the main chain. Decode the old branch inside
// the read transaction without retaining a database-owned byte slice.
func (m *Manager) offlineBlock(hash *chainhash.Hash, height int32) (*btcutil.Block, error) {
	var block *btcutil.Block
	err := m.db.View(func(tx database.Tx) error {
		raw, err := tx.FetchBlock(hash)
		if err != nil {
			return err
		}
		reader := bytes.NewReader(raw)
		block, err = btcutil.NewBlockFromReader(reader)
		if err != nil || reader.Len() != 0 || *block.Hash() != *hash ||
			len(block.MsgBlock().Transactions) == 0 || height <= 0 {
			return database.Error{ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("invalid offline index block %v at height %d", hash, height), Err: err}
		}
		block.SetHeight(height)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return block, nil
}

// The chain deletes the spend journal when it detaches a block. Indexes
// that were disabled at the time must undo that block without its journal.
func (m *Manager) offlineInputs(chain *blockchain.BlockChain, index Indexer,
	block *btcutil.Block, interrupt <-chan struct{}) ([]blockchain.SpentTxOut, error) {

	switch index.(type) {
	case *TxIndex, *CfIndex:
		// Transactions and filters are removed by hash.
		return nil, nil
	case *AddrIndex:
		return m.offlineAddressInputs(chain, block, interrupt)
	default:
		// Preserve the full journal requirement for other indexers.
		return chain.FetchSpendJournal(block)
	}
}

// Address removal only reads previous output scripts. Group references to
// each transaction while retaining their original spend order.
func (m *Manager) offlineAddressInputs(chain *blockchain.BlockChain,
	block *btcutil.Block, interrupt <-chan struct{}) ([]blockchain.SpentTxOut, error) {

	type reference struct {
		position int
		output   uint32
	}
	missing := make(map[chainhash.Hash][]reference)
	var spent []blockchain.SpentTxOut
	for _, tx := range block.MsgBlock().Transactions[1:] {
		if interruptRequested(interrupt) {
			return nil, errInterruptRequested
		}
		for _, in := range tx.TxIn {
			op := in.PreviousOutPoint
			missing[op.Hash] = append(missing[op.Hash], reference{len(spent), op.Index})
			spent = append(spent, blockchain.SpentTxOut{})
		}
	}
	resolve := func(tx *btcutil.Tx) error {
		hash := *tx.Hash()
		outputs := tx.MsgTx().TxOut
		for _, ref := range missing[hash] {
			if uint64(ref.output) >= uint64(len(outputs)) {
				return database.Error{ErrorCode: database.ErrCorruption,
					Description: fmt.Sprintf("missing output %v:%d during address index rollback", hash, ref.output)}
			}
			// A decoded script may share the entire transaction buffer.
			spent[ref.position].PkScript = bytes.Clone(outputs[ref.output].PkScript)
		}
		delete(missing, hash)
		return nil
	}

	// Address indexing requires the transaction index. It may still be
	// on the old branch, or may already have followed a new one.
	txi := NewTxIndex(m.db)
	for hash := range missing {
		if interruptRequested(interrupt) {
			return nil, errInterruptRequested
		}
		tx, _, err := txi.FetchTransaction(&hash)
		if err != nil {
			return nil, err
		}
		if interruptRequested(interrupt) {
			return nil, errInterruptRequested
		}
		if tx != nil {
			if err := resolve(tx); err != nil {
				return nil, err
			}
		}
	}

	// Recover transactions unique to the former branch, including outputs
	// created in the block being undone. Stop at the common ancestor.
	for len(missing) != 0 {
		if interruptRequested(interrupt) {
			return nil, errInterruptRequested
		}
		for _, tx := range block.Transactions() {
			if interruptRequested(interrupt) {
				return nil, errInterruptRequested
			}
			if err := resolve(tx); err != nil {
				return nil, err
			}
		}
		if len(missing) == 0 {
			break
		}
		parent := &block.MsgBlock().Header.PrevBlock
		if chain.MainChainHasBlock(parent) {
			return nil, database.Error{ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("missing %d previous transactions during address index rollback", len(missing))}
		}
		var err error
		block, err = m.offlineBlock(parent, block.Height()-1)
		if err != nil {
			return nil, err
		}
	}
	if interruptRequested(interrupt) {
		return nil, errInterruptRequested
	}
	return spent, nil
}
