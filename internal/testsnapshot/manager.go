// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package testsnapshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/expiryindex/compact"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

type mirrorManager struct {
	blockchain.IndexManager
	db      database.DB
	p       *chaincfg.Params
	idx     *expiryindex.ExpiryIndex
	initial usage // immutable after Init
}

// WithMirror keeps v6 authoritative and stages a second packed mapping
// in the exact transaction supplied by the chain. Never use a notification
// callback or separate commit for a consensus-adjacent state transition.
func WithMirror(db database.DB, p *chaincfg.Params, manager blockchain.IndexManager, idx *expiryindex.ExpiryIndex) blockchain.IndexManager {
	return &mirrorManager{IndexManager: manager, db: db, p: p, idx: idx}
}

// The consensus expiry root excludes amounts, scripts and coinbase flags.
// Keep an additional local checksum over every byte used to rebuild each
// UTXO. It is never transmitted in a block or used as a consensus root.
var fullKey = []byte("obtc-test-snapshot-full-outputs-v1")

func updateFull(full *expiryindex.MuHash, u coin, window uint64, remove bool) {
	b := outputHeader(u, window)
	record := append(b[:], u.PkScript...)
	if remove {
		full.Remove(record)
	} else {
		full.Add(record)
	}
}

func loadFull(tx database.Tx) (*expiryindex.MuHash, error) {
	full := expiryindex.NewMuHash()
	if err := full.Deserialize(tx.Metadata().Get(fullKey)); err != nil {
		return nil, err
	}
	return full, nil
}

func seedMirror(ctx context.Context, db database.DB, p *chaincfg.Params, outputs []coin, v proof) error {
	base := v.Base
	full := expiryindex.NewMuHash()
	rows := make([]compact.Row, len(outputs))
	initial := usage{tip: base.Tip}
	window := chaincfg.GetExpiryParams(p).WindowBlocks
	for i, u := range outputs {
		if err := ctx.Err(); err != nil {
			return err
		}
		initial.apply(full, u, window, false)
		rows[i] = compact.Row{OutPoint: u.OutPoint, Amount: u.Amount, ExpiryKey: uint64(u.BlockHeight) + window}
	}
	return db.Update(func(tx database.Tx) error {
		if err := initial.check(); err != nil {
			return err
		}
		if err := tx.Metadata().Put(usageKey, initial.encode()); err != nil {
			return err
		}
		digest := v.digest()
		if err := tx.Metadata().Put([]byte(markerName), digest[:]); err != nil {
			return err
		}
		if err := tx.Metadata().Put(fullKey, full.Serialize()); err != nil {
			return err
		}
		return compact.InitTestMirror(ctx, tx, p, base.Tip, rows, base.Root)
	})
}

func auditMirror(ctx context.Context, db database.DB, p *chaincfg.Params, c *coins, st checkpoint) (compact.Revision, error) {
	var rev compact.Revision
	window := chaincfg.GetExpiryParams(p).WindowBlocks
	computed := expiryindex.NewMuHash()
	for _, u := range c.entries {
		if err := ctx.Err(); err != nil {
			return rev, err
		}
		updateFull(computed, u, window, false)
	}
	err := db.View(func(tx database.Tx) error {
		full, err := loadFull(tx)
		if err != nil {
			return err
		}
		if raw := tx.Metadata().Get(usageKey); raw != nil && !bytes.Equal(raw, measured(c, st.Tip).encode()) {
			return errors.New("live UTXO counts mismatch")
		}
		if computed.Digest() != full.Digest() {
			return errors.New("live UTXO content checksum mismatch")
		}
		rev, err = compact.AuditTestMirror(ctx, tx, p, st.Tip, st.Root, st.Rows, func(r compact.Row) error {
			u, ok := c.entries[r.OutPoint]
			if !ok || uint64(u.BlockHeight)+window != r.ExpiryKey || u.Amount != r.Amount {
				return fmt.Errorf("compact mapping differs for %s", r.OutPoint)
			}
			return nil
		})
		return err
	})
	return rev, err
}

func (m *mirrorManager) Init(chain *blockchain.BlockChain, interrupt <-chan struct{}) error {
	if err := network(m.p); err != nil {
		return err
	}
	if m.IndexManager == nil || m.idx == nil {
		return errors.New("missing native expiry manager")
	}
	if err := m.IndexManager.Init(chain, interrupt); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-interrupt:
			cancel()
		case <-ctx.Done():
		}
	}()
	// Crash recovery and normal index startup have already run.
	c, st, err := readState(ctx, m.db, m.p)
	if err != nil {
		return err
	}
	if _, err = auditMirror(ctx, m.db, m.p, c, st); err != nil {
		return err
	}
	m.initial = measured(c, st.Tip)
	return m.initial.check()
}

// blockEdits preserves transaction order, including outputs created and
// spent inside a block. Detach is the exact reverse of attach.
func blockEdits(b *btcutil.Block, spent []blockchain.SpentTxOut, window uint64,
	detach bool, full *expiryindex.MuHash, counts *usage) ([]compact.Edit, error) {
	var edits []compact.Edit
	n := 0
	for i, tx := range b.Transactions() {
		if i != 0 {
			for _, in := range tx.MsgTx().TxIn {
				if n >= len(spent) {
					return nil, errors.New("missing compact spend")
				}
				prev := spent[n]
				n++
				if prev.Height <= 0 || prev.Height > b.Height() {
					return nil, errors.New("invalid compact spend height")
				}
				counts.apply(full, coin{
					OutPoint: in.PreviousOutPoint, BlockHeight: prev.Height,
					Amount: prev.Amount, IsCoinBase: prev.IsCoinBase, PkScript: prev.PkScript,
				}, window, !detach)
				edits = append(edits, compact.Edit{Remove: !detach, Row: compact.Row{OutPoint: in.PreviousOutPoint,
					Amount: prev.Amount, ExpiryKey: uint64(prev.Height) + window}})
			}
		}
		for j, out := range tx.MsgTx().TxOut {
			if txscript.IsUnspendable(out.PkScript) {
				continue
			}
			op := wire.OutPoint{Hash: *tx.Hash(), Index: uint32(j)}
			counts.apply(full, coin{
				OutPoint: op, BlockHeight: b.Height(), Amount: out.Value,
				IsCoinBase: i == 0, PkScript: out.PkScript,
			}, window, detach)
			edits = append(edits, compact.Edit{Remove: detach, Row: compact.Row{OutPoint: op,
				Amount: out.Value, ExpiryKey: uint64(b.Height()) + window}})
		}
	}
	if n != len(spent) {
		return nil, errors.New("unused compact spends")
	}
	if detach {
		slices.Reverse(edits)
	}
	return edits, nil
}

func (m *mirrorManager) stage(tx database.Tx, b *btcutil.Block, spent []blockchain.SpentTxOut, detach bool) error {
	parent := compact.Tip{Height: b.Height() - 1, Hash: b.MsgBlock().Header.PrevBlock}
	child := compact.Tip{Height: b.Height(), Hash: *b.Hash()}
	prev, next := parent, child
	if detach {
		prev, next = child, parent
	}
	want, err := m.idx.TestSnapshotRoot(tx, next.Hash, next.Height)
	if err != nil {
		return err
	}
	full, err := loadFull(tx)
	if err != nil {
		return err
	}
	counts, err := m.readUsage(tx, prev)
	if err != nil {
		return err
	}
	window := chaincfg.GetExpiryParams(m.p).WindowBlocks
	edits, err := blockEdits(b, spent, window, detach, full, &counts)
	if err != nil {
		return err
	}
	counts.tip = next
	if err := counts.check(); err != nil {
		return err
	}
	if err := tx.Metadata().Put(usageKey, counts.encode()); err != nil {
		return err
	}
	if err := compact.UpdateTestMirror(tx, m.p, prev, next, edits, want); err != nil {
		return err
	}
	return tx.Metadata().Put(fullKey, full.Serialize())
}

func (m *mirrorManager) update(tx database.Tx, b *btcutil.Block, spent []blockchain.SpentTxOut, detach bool) error {
	if err := m.stage(tx, b, spent, detach); err != nil {
		if errors.Is(err, errCapacity) {
			return err
		}
		// A local storage disagreement never marks a peer's block invalid.
		return database.Error{ErrorCode: database.ErrCorruption, Description: "test snapshot mirror update failed", Err: err}
	}
	return nil
}

func (m *mirrorManager) ConnectBlock(tx database.Tx, b *btcutil.Block, spent []blockchain.SpentTxOut) error {
	if err := m.IndexManager.ConnectBlock(tx, b, spent); err != nil {
		return err
	}
	return m.update(tx, b, spent, false)
}

func (m *mirrorManager) DisconnectBlock(tx database.Tx, b *btcutil.Block, spent []blockchain.SpentTxOut) error {
	if err := m.IndexManager.DisconnectBlock(tx, b, spent); err != nil {
		return err
	}
	return m.update(tx, b, spent, true)
}
