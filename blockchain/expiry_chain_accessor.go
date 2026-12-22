// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"fmt"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// ExpiryChainAccessor wraps a BlockChain to satisfy the
// expiryindex.ChainAccessor interface. This adapter lives in the blockchain
// package because it needs access to package-private helpers (ForEachUTXO
// iterates the internal UTXO set).
type ExpiryChainAccessor struct {
	chain *BlockChain
}

// NewExpiryChainAccessor returns an adapter that bridges BlockChain to the
// expiryindex.ChainAccessor interface.
func NewExpiryChainAccessor(chain *BlockChain) *ExpiryChainAccessor {
	return &ExpiryChainAccessor{chain: chain}
}

// BestHeight returns the current best chain tip height.
func (a *ExpiryChainAccessor) BestHeight() int32 {
	return a.chain.BestSnapshot().Height
}

// MainChainHasBlock lets the index manager unwind a detached index tip
// before the expiry index attempts to catch up with the current branch.
func (a *ExpiryChainAccessor) MainChainHasBlock(hash *chainhash.Hash) bool {
	return a.chain.MainChainHasBlock(hash)
}

// BlockByHeight returns the block at the given height on the main chain.
func (a *ExpiryChainAccessor) BlockByHeight(height int32) (*btcutil.Block, error) {
	return a.chain.BlockByHeight(height)
}

// FetchSpendJournal returns spent transaction outputs for the given block.
func (a *ExpiryChainAccessor) FetchSpendJournal(block *btcutil.Block) ([]SpentTxOut, error) {
	return a.chain.FetchSpendJournal(block)
}

// ForEachUTXO iterates over all unspent outputs.
func (a *ExpiryChainAccessor) ForEachUTXO(fn func(outpoint wire.OutPoint, height int32) error) error {
	return a.chain.ForEachUTXO(fn)
}

// ForEachUTXOWithAmount iterates over all unspent outputs with amount data.
func (a *ExpiryChainAccessor) ForEachUTXOWithAmount(fn func(outpoint wire.OutPoint,
	height int32, amount int64) error) error {

	return a.chain.ForEachUTXOWithAmount(fn)
}

// ForEachUTXOAtTip pins an on-disk expiry rebuild to the same recovered
// snapshot as the active node. Block connection holds the write lock, so
// the checkpoint cannot move during iteration.
func (a *ExpiryChainAccessor) ForEachUTXOAtTip(height int32,
	fn func(wire.OutPoint, int32, int64) error) (chainhash.Hash, error) {

	b := a.chain
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	best := b.BestSnapshot()
	if best.Height != height {
		return chainhash.Hash{}, fmt.Errorf("active height %d does not match requested UTXO snapshot %d", best.Height, height)
	}
	err := b.db.View(func(tx database.Tx) error {
		if err := VerifyUTXOCheckpoint(tx, height, best.Hash); err != nil {
			return err
		}
		return walkUTXOSetInTx(tx, func(op wire.OutPoint, entry *UtxoEntry) error {
			return fn(op, entry.BlockHeight(), entry.Amount())
		})
	})
	if err != nil {
		return chainhash.Hash{}, err
	}
	return best.Hash, nil
}
