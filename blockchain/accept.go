// Copyright (c) 2013-2017 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"fmt"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
)

// maybeAcceptBlock potentially accepts a block into the block chain and, if
// accepted, returns whether or not it is on the main chain.  It performs
// several validation checks which depend on its position within the block chain
// before adding it.  The block is expected to have already gone through
// ProcessBlock before calling this function with it.
//
// The node is non-nil only when resuming a previously stored block.
// The flags are also passed to checkBlockContext and connectBestChain.  See
// their documentation for how the flags modify their behavior.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) maybeAcceptBlock(block *btcutil.Block, flags BehaviorFlags, node *blockNode) (bool, error) {
	// The height of this block is one more than the referenced previous
	// block.
	prevHash := &block.MsgBlock().Header.PrevBlock
	prevNode := b.index.LookupNode(prevHash)
	if prevNode == nil {
		str := fmt.Sprintf("previous block %s is unknown", prevHash)
		return false, ruleError(ErrPreviousBlockUnknown, str)
	} else if b.index.NodeStatus(prevNode).KnownInvalid() {
		str := fmt.Sprintf("previous block %s is known to be invalid", prevHash)
		return false, ruleError(ErrInvalidAncestorBlock, str)
	}

	blockHeight := prevNode.height + 1
	block.SetHeight(blockHeight)

	// The block must pass all of the validation rules which depend on the
	// position of the block within the block chain.
	err := b.checkBlockContext(block, prevNode, flags)
	if err != nil {
		return false, err
	}

	// Reuse a pending node on retry. Descendants can already point to it.
	if node == nil {
		// Persist the data and its index row together. Publish the node only
		// after commit, so a failed write cannot suppress a later retry as
		// a duplicate. The block may still end up on a side chain.
		node = newBlockNode(&block.MsgBlock().Header, prevNode)
		node.status = statusDataStored
		err = b.db.Update(func(dbTx database.Tx) error {
			if err := dbStoreBlock(dbTx, block); err != nil {
				return err
			}
			return dbStoreBlockNode(dbTx, node)
		})
		if err != nil {
			return false, err
		}
		b.index.Lock()
		b.index.addNode(node)
		b.index.Unlock()
	}

	// Connect the passed block to the chain while respecting proper chain
	// selection according to the chain with the most proof of work.  This
	// also handles validation of the transaction scripts.
	isMainChain, err := b.connectBestChain(node, block, flags)
	if err != nil {
		if !b.bestChain.Contains(node) {
			return false, err
		}
		// The separate UTXO cache flush failed after the chain commit.
		// Publish the acceptance exactly once, but stop further writes.
		// The parent is now a duplicate, so release its immediate
		// children for redelivery. Their own descendants stay queued.
		for len(b.prevOrphans[node.hash]) > 0 {
			b.removeOrphanBlock(b.prevOrphans[node.hash][0])
		}
	}

	// Notify the caller that the new block was accepted into the block
	// chain.  The caller would typically want to react by relaying the
	// inventory to other peers.
	func() {
		b.chainLock.Unlock()
		defer b.chainLock.Lock()
		b.sendNotification(NTBlockAccepted, block)
	}()

	return isMainChain, err
}
