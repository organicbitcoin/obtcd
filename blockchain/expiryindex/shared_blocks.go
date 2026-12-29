// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package expiryindex

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// One block-local transition serves normal connect/disconnect and the
// rollback-only reorg simulation. Local storage errors remain ordinary
// errors. Only the original consensus verifier returns commitment errors.
func (idx *ExpiryIndex) applyShared(dbTx database.Tx, block *btcutil.Block, spent []blockchain.SpentTxOut, undo, prospective bool) error {
	h := block.Height()
	txs := block.Transactions()
	if h <= 0 || len(txs) == 0 || idx.disabled || idx.params != sharedutxo.Params(dbTx) {
		return errors.New("invalid shared block or network")
	}
	s, err := loadSharedState(dbTx)
	if err != nil {
		return err
	}
	prev, hash := block.MsgBlock().Header.PrevBlock, *block.Hash()
	from, to := prev, hash
	start, end := h-1, h
	if undo {
		from, to = to, from
		start, end = end, start
	}
	if s.hash != from || s.height != start {
		return fmt.Errorf("shared transition does not extend %d/%s", s.height, s.hash)
	}
	var parent [32]byte
	if !undo {
		if idx.isCommitmentActive(h) {
			if err := idx.validateExpiryCommitment(block, s.root.Digest()); err != nil {
				return err
			}
		}
		parent = s.checksum(dbTx, true)
	}

	n := 0
	for _, tx := range txs[1:] {
		n += len(tx.MsgTx().TxIn)
	}
	noJournal := prospective && !undo && spent == nil
	if !noJournal && len(spent) != n {
		return fmt.Errorf("shared spend journal has %d entries, expected %d", len(spent), n)
	}
	batch := sharedutxo.NewBatch(dbTx)
	add := func(c sharedutxo.Coin) error {
		if err := batch.Add(c); err != nil {
			return err
		}
		s.root.Add(computeEntryData(&c.Point, idx.expiryParams.CalculateExpiryKey(c.Height)))
		return nil
	}
	remove := func(op wire.OutPoint, want *sharedutxo.Coin) error {
		c, err := batch.Spend(op, want)
		if err != nil {
			return err
		}
		// Record exactly what the provisional attach consumed. The view
		// may detach this block again before the transaction is discarded.
		if noJournal {
			spent = append(spent, blockchain.SpentTxOut{
				Amount: c.Amount, Height: c.Height, PkScript: c.Script, IsCoinBase: c.Coinbase,
			})
		}
		s.root.Remove(computeEntryData(&op, idx.expiryParams.CalculateExpiryKey(c.Height)))
		return nil
	}
	outputs := func(tx *btcutil.Tx, coinbase bool) error {
		for i, out := range tx.MsgTx().TxOut {
			if txscript.IsUnspendable(out.PkScript) {
				continue
			}
			c := sharedutxo.Coin{Point: wire.OutPoint{Hash: *tx.Hash(), Index: uint32(i)}, Amount: out.Value,
				Script: out.PkScript, Height: h, Coinbase: coinbase}
			if undo {
				if err := remove(c.Point, &c); err != nil {
					return err
				}
			} else if err := add(c); err != nil {
				return err
			}
		}
		return nil
	}
	inputs := func(tx *btcutil.Tx, offset int) error {
		for i, in := range tx.MsgTx().TxIn {
			op := in.PreviousOutPoint
			if noJournal {
				if err := remove(op, nil); err != nil {
					return err
				}
				continue
			}
			j := spent[offset+i]
			if j.Height < 1 || j.Height > h {
				return errors.New("shared spend journal height outside chain")
			}
			c := sharedutxo.Coin{Point: op, Amount: j.Amount, Script: j.PkScript, Height: j.Height, Coinbase: j.IsCoinBase}
			if undo {
				if err := add(c); err != nil {
					return err
				}
			} else if err := remove(op, &c); err != nil {
				return err
			}
		}
		return nil
	}

	if undo {
		for i := len(txs) - 1; i >= 0; i-- {
			if err := outputs(txs[i], i == 0); err != nil {
				return err
			}
			if i != 0 {
				n -= len(txs[i].MsgTx().TxIn)
				if err := inputs(txs[i], n); err != nil {
					return err
				}
			}
		}
	} else {
		offset := 0
		for i, tx := range txs {
			if i != 0 {
				if err := inputs(tx, offset); err != nil {
					return err
				}
				offset += len(tx.MsgTx().TxIn)
			}
			if err := outputs(tx, i == 0); err != nil {
				return err
			}
		}
	}
	digest, err := blockchain.SharedUndoDigest(block, spent)
	if err != nil {
		return err
	}
	if !undo {
		if err := sharedutxo.SaveGuard(dbTx, hash, parent, digest); err != nil {
			return err
		}
	}
	d, err := batch.Apply(s.pages)
	if err != nil {
		return err
	}
	live := int64(s.stats.totalUTXOs) + d.Outputs
	occupied := int64(s.stats.totalExpiryKeys) + d.Heights
	if live < 0 || occupied < 0 {
		return errors.New("shared counter underflow")
	}
	s.stats = persistedIndexStats{totalUTXOs: uint64(live), totalExpiryKeys: uint64(occupied)}
	s.height, s.hash = end, to
	if live == 0 {
		if err := checkSharedPresence(dbTx, s.stats, true); err != nil {
			return err
		}
	}
	if undo {
		parent = s.checksum(dbTx, true)
		if err := sharedutxo.CheckGuard(dbTx, hash, digest, &parent); err != nil {
			return err
		}
		if idx.isCommitmentActive(h) && idx.validateExpiryCommitment(block, s.root.Digest()) != nil {
			return errors.New("shared rollback disagrees with stored block commitment")
		}
	}
	return s.save(dbTx)
}
