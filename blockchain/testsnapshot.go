// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package blockchain

import (
	"context"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// TestSnapshotBase is an operator-trusted historical checkpoint. The first
// retained body is Block. Headers excludes both genesis and that block.
// This API only exists in experimental builds. It never authenticates the
// operator's choice of historical state.
type TestSnapshotBase struct {
	Headers   []wire.BlockHeader
	Block     *btcutil.Block
	Spent     []SpentTxOut
	TotalTxns uint64
	Outputs   []UTXOSnapshotEntry
}

// InstallTestSnapshotBase writes a fresh, private staging database. Never
// expose it on failure, or before verifying the replay and durable contents.
// Bounded transactions avoid pinning all writes in one ffldb transaction.
func InstallTestSnapshotBase(ctx context.Context, db database.DB, p *chaincfg.Params, base TestSnapshotBase) error {
	if p != &chaincfg.ObtcTestNetParams && p != &chaincfg.ObtcRegTestParams {
		return errors.New("test snapshots require stock OBTC test parameters")
	}
	block := base.Block
	if block == nil || len(base.Headers) == 0 || int64(block.Height()) != int64(len(base.Headers))+1 {
		return errors.New("invalid first retained test block")
	}
	if err := db.View(func(tx database.Tx) error {
		if HasChainState(tx) {
			return errors.New("refusing to install a snapshot into existing chain state")
		}
		return ctx.Err()
	}); err != nil {
		return err
	}
	clock := NewMedianTime()
	chain, err := New(&Config{DB: db, ChainParams: p, TimeSource: clock, Checkpoints: p.Checkpoints,
		UtxoCacheMaxSize: 8 << 20, Interrupt: ctx.Done()})
	if err != nil {
		return err
	}
	if err := CheckBlockSanity(block, p.PowLimit, clock); err != nil {
		return err
	}
	if err := checkTransactionTotal(block, base.TotalTxns); err != nil {
		return err
	}
	if len(base.Spent) != countSpentOutputs(block) {
		return errors.New("incorrect first retained spend count")
	}
	for _, s := range base.Spent {
		if s.Height <= 0 || s.Height > block.Height() || s.Amount < 0 ||
			s.Amount > btcutil.MaxSatoshi || txscript.IsUnspendable(s.PkScript) {
			return errors.New("invalid first retained spend")
		}
	}

	// Only the pinned checkpoint substitutes for validation of old bodies.
	// Always validate header linkage, work, contextual difficulty, time,
	// versions and checkpoints from the actual network genesis.
	parent := chain.bestChain.Tip()
	chain.chainLock.Lock()
	defer chain.chainLock.Unlock()
	const batch = 4096
	for start := 0; start < len(base.Headers); start += batch {
		err = db.Update(func(tx database.Tx) error {
			for i := start; i < min(start+batch, len(base.Headers)); i++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				h := &base.Headers[i]
				if h.PrevBlock != parent.hash {
					return fmt.Errorf("wrong header parent at %d", i+1)
				}
				if err := CheckBlockHeaderSanity(h, p.PowLimit, clock, BFNone); err != nil {
					return err
				}
				if err := CheckBlockHeaderContext(h, parent, BFNone, chain, false); err != nil {
					return err
				}
				node := newBlockNode(h, parent)
				node.status = statusValid
				if err := dbStoreBlockNode(tx, node); err != nil {
					return err
				}
				if err := dbPutBlockIndex(tx, &node.hash, node.height); err != nil {
					return err
				}
				parent = node
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if block.MsgBlock().Header.PrevBlock != parent.hash {
		return errors.New("first retained block is detached")
	}
	if err := chain.checkBlockContext(block, parent, BFNone); err != nil {
		return err
	}
	tip := newBlockNode(&block.MsgBlock().Header, parent)
	tip.status = statusValid | statusDataStored
	for start := 0; start < len(base.Outputs); start += batch {
		err = db.Update(func(tx database.Tx) error {
			bucket, err := dbUtxoBucket(tx)
			if err != nil {
				return err
			}
			for _, out := range base.Outputs[start:min(start+batch, len(base.Outputs))] {
				if err := ctx.Err(); err != nil {
					return err
				}
				if out.BlockHeight <= 0 || out.BlockHeight > tip.height || out.Amount < 0 || out.Amount > btcutil.MaxSatoshi ||
					txscript.IsUnspendable(out.PkScript) {
					return errors.New("invalid checkpoint output")
				}
				prior, err := dbFetchUtxoEntry(tx, bucket, out.OutPoint)
				if err != nil {
					return err
				}
				if prior != nil {
					return fmt.Errorf("duplicate checkpoint output %s", out.OutPoint)
				}
				entry := NewUtxoEntry(wire.NewTxOut(out.Amount, out.PkScript), out.BlockHeight, out.IsCoinBase)
				if err := dbPutUtxoEntry(bucket, out.OutPoint, entry); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	snap := newBestState(tip, uint64(block.MsgBlock().SerializeSize()), uint64(GetBlockWeight(block)),
		uint64(len(block.Transactions())), base.TotalTxns, CalcPastMedianTime(tip))
	return db.Update(func(tx database.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := dbStoreBlockNode(tx, tip); err != nil {
			return err
		}
		if err := dbPutBlockIndex(tx, &tip.hash, tip.height); err != nil {
			return err
		}
		if err := dbStoreBlock(tx, block); err != nil {
			return err
		}
		if err := dbPutSpendJournalEntry(tx, &tip.hash, base.Spent); err != nil {
			return err
		}
		if err := dbPutBestState(tx, snap, tip.workSum); err != nil {
			return err
		}
		if err := dbPutUtxoStateConsistency(tx, &tip.hash); err != nil {
			return err
		}
		return ffldb.MarkTestSnapshotPruned(tx)
	})
}
