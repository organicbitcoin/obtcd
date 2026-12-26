// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"container/list"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
)

// branchUpdates holds proposed block statuses under the chain write lock.
// A failed write must never make the active chain appear invalid.
type branchUpdates map[*blockNode]blockStatus

func (updates branchUpdates) store(tx database.Tx) error {
	return updates.storeInterruptible(tx, nil)
}

func (updates branchUpdates) storeInterruptible(tx database.Tx, interrupt <-chan struct{}) error {
	for node, status := range updates {
		if interrupt != nil && interruptRequested(interrupt) {
			return ErrInterruptRequested
		}
		row := *node
		row.status = status
		if err := dbStoreBlockNode(tx, &row); err != nil {
			return err
		}
	}
	if interrupt != nil && interruptRequested(interrupt) {
		return ErrInterruptRequested
	}
	return nil
}

func (updates branchUpdates) publish(index *blockIndex) {
	if len(updates) == 0 {
		return
	}
	index.Lock()
	defer index.Unlock()
	for node, status := range updates {
		node.status = status
		delete(index.dirty, node)
	}
}

// commitBranchUpdates persists an operator action that needs no detach.
// For an active branch the last detach writes the updates in its transaction.
func (b *BlockChain) commitBranchUpdates(updates branchUpdates) error {
	if len(updates) == 0 {
		return nil
	}
	if err := b.db.Update(updates.store); err != nil {
		return err
	}
	updates.publish(b.index)
	return nil
}

// branchStatuses propagates invalidity from root through all its forks.
// A separate failure below root survives reconsideration of root, as does
// a failed parent when a child alone is reconsidered. Only ordinary block
// verification can set statusValid again.
func (b *BlockChain) branchStatuses(root *blockNode, tips []*blockNode, invalidate bool) branchUpdates {
	status := b.index.NodeStatus(root) &^ (statusValidateFailed | statusInvalidAncestor)
	if invalidate {
		status |= statusValidateFailed
	}
	if root.parent != nil && b.index.NodeStatus(root.parent).KnownInvalid() {
		status |= statusInvalidAncestor
	}
	if status.KnownInvalid() {
		status &^= statusValid
	}
	updates := branchUpdates{root: status}
	var path []*blockNode
	for _, tip := range tips {
		if !tip.IsAncestor(root) {
			continue
		}
		// Stop at the first shared ancestor already visited. Propagate
		// the result in parent-first order along the remaining path.
		path = path[:0]
		for n := tip; n != nil; n = n.parent {
			if _, seen := updates[n]; seen {
				break
			}
			path = append(path, n)
		}
		for i := len(path) - 1; i >= 0; i-- {
			n := path[i]
			next := b.index.NodeStatus(n) &^ statusInvalidAncestor
			if updates[n.parent].KnownInvalid() {
				next |= statusInvalidAncestor
			}
			if next.KnownInvalid() {
				next &^= statusValid
			}
			updates[n] = next
		}
	}
	for node, status := range updates {
		if b.index.NodeStatus(node) == status {
			delete(updates, node)
		}
	}
	return updates
}

// flushBranchStatus keeps a validation result and any failure writing the
// resulting block statuses. A plain RuleError must stay a plain RuleError
// on success, while a failed write must reach the storage failure handler.
func (b *BlockChain) flushBranchStatus(result error) error {
	if err := b.index.flushToDB(); err != nil {
		return errors.Join(result, fmt.Errorf("flush block status: %w", err))
	}
	return result
}

// activateBestBranch considers the highest-work eligible prefix of each
// candidate branch. Keep the current tip on equal work. A branch rejected
// by validation may have an eligible sibling or parent. Storage errors
// must reach the operator instead of being treated as invalid blocks.
func (b *BlockChain) activateBestBranch(tips []*blockNode) error {
	for {
		current := b.bestChain.Tip()
		best := current
		for _, tip := range tips {
			for tip != nil && tip.workSum.Cmp(best.workSum) > 0 {
				if !b.index.NodeStatus(tip).KnownInvalid() {
					best = tip
					break
				}
				tip = tip.parent
			}
		}
		if best == current {
			// A prior status flush may have failed after marking the
			// candidate ineligible in memory. An operator retry must
			// persist that decision even when there is no branch to attach.
			return b.flushBranchStatus(nil)
		}

		detach, attach := b.getReorganizeNodes(best)
		data, err := b.verifyReorganizationValidity(detach, attach)
		err = b.flushBranchStatus(err)
		if err != nil {
			if _, invalid := err.(RuleError); invalid && b.index.NodeStatus(best).KnownInvalid() {
				continue
			}
			return err
		}
		// getReorganizeNodes also marks newly discovered invalid
		// descendants and returns empty lists in that case.
		if b.index.NodeStatus(best).KnownInvalid() {
			continue
		}
		err = b.applyReorganization(detach, attach, data, nil)
		if err == ErrReorganizationChanged && b.index.NodeStatus(best).KnownInvalid() {
			// A notification allowed another operator action to withdraw
			// the preferred fork. Include the newly detached tip as well.
			tips = b.index.InactiveTips(b.bestChain)
			continue
		}
		return err
	}
}

// InvalidateBlock invalidates the block and its descendants. When the block
// is active, detach to its parent and check the remaining branches for a
// higher-work alternative. This function is safe for concurrent access.
func (b *BlockChain) InvalidateBlock(hash *chainhash.Hash) error {
	b.chainLock.Lock()
	defer b.chainLock.Unlock()

	node := b.index.LookupNode(hash)
	if node == nil {
		return fmt.Errorf("requested block hash of %s is not found and thus cannot be invalidated", hash)
	}
	if node.height == 0 {
		return fmt.Errorf("genesis block %s cannot be invalidated", hash)
	}
	// A block that only inherited invalidity still needs its own failure
	// flag. Otherwise reconsidering the ancestor forgets this request.
	if b.index.NodeStatus(node)&statusValidateFailed != 0 {
		// The final detach can commit before an alternative branch
		// finishes connecting. Retry that selection after a write error.
		return b.activateBestBranch(b.index.InactiveTips(b.bestChain))
	}

	if !b.bestChain.Contains(node) {
		tips := b.index.InactiveTips(b.bestChain)
		return b.commitBranchUpdates(b.branchStatuses(node, tips, true))
	}

	detach := list.New()
	for n := b.bestChain.Tip(); n != node.parent; n = n.parent {
		detach.PushBack(n)
	}
	if err := b.reorganizeChain(detach, list.New(), node); err != nil {
		return err
	}
	return b.activateBestBranch(b.index.InactiveTips(b.bestChain))
}

// ReconsiderBlock clears the requested failure, then checks every branch
// descending from it. This function is safe for concurrent access.
func (b *BlockChain) ReconsiderBlock(hash *chainhash.Hash) error {
	b.chainLock.Lock()
	defer b.chainLock.Unlock()

	node := b.index.LookupNode(hash)
	if node == nil {
		return fmt.Errorf("requested block hash of %s is not found and thus cannot be reconsidered", hash)
	}
	tips := b.index.InactiveTips(b.bestChain)
	candidates := tips[:0]
	for _, tip := range tips {
		if tip == node || tip.IsAncestor(node) {
			candidates = append(candidates, tip)
		}
	}
	// A failed attach can leave the requested block active while a
	// higher-work descendant is still waiting to be connected. Do not
	// clear any further failures when retrying that selection.
	if !b.bestChain.Contains(node) {
		updates := b.branchStatuses(node, candidates, false)
		if err := b.commitBranchUpdates(updates); err != nil {
			return err
		}
	}
	return b.activateBestBranch(candidates)
}
