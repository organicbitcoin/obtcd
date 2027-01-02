// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package testsnapshot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/expiryindex/compact"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

func decodeBlock(raw []byte, height int32) (*btcutil.Block, error) {
	r := bytes.NewReader(raw)
	block, err := btcutil.NewBlockFromReader(r)
	if err != nil {
		return nil, err
	}
	if r.Len() != 0 || len(block.MsgBlock().Transactions) == 0 {
		return nil, errors.New("invalid snapshot block framing")
	}
	block.SetHeight(height)
	return block, nil
}

func activeBlock(db database.DB, height int32) (*btcutil.Block, []blockchain.SpentTxOut, error) {
	hash, err := blockchain.HashByHeightFromDB(db, height)
	if err != nil {
		return nil, nil, err
	}
	var block *btcutil.Block
	var spent []blockchain.SpentTxOut
	err = db.View(func(tx database.Tx) error {
		raw, err := tx.FetchBlock(hash)
		if err != nil {
			return err
		}
		block, err = decodeBlock(raw, height)
		if err != nil {
			return err
		}
		if *block.Hash() != *hash {
			return errors.New("retained block hash mismatch")
		}
		spent, err = blockchain.FetchSpendJournalInTx(tx, block)
		return err
	})
	return block, spent, err
}

// Reverse transactions in dependency order. A spend inside the same block
// must re-create the output before we remove the creating transaction.
// No source database mutation or change to the live chain is involved.
func (c *coins) undo(block *btcutil.Block, spent []blockchain.SpentTxOut) error {
	txs := block.Transactions()
	n := len(spent)
	for t := len(txs) - 1; t >= 0; t-- {
		tx := txs[t]
		for j, out := range tx.MsgTx().TxOut {
			if txscript.IsUnspendable(out.PkScript) {
				continue
			}
			op := wire.OutPoint{Hash: *tx.Hash(), Index: uint32(j)}
			u, ok := c.entries[op]
			if !ok || u.BlockHeight != block.Height() || u.IsCoinBase != (t == 0) ||
				u.Amount != out.Value || !bytes.Equal(u.PkScript, out.PkScript) {
				return fmt.Errorf("inconsistent created output %s at height %d", op, block.Height())
			}
			c.scriptBytes -= len(u.PkScript)
			delete(c.entries, op)
		}
		if t == 0 {
			continue
		}
		ins := tx.MsgTx().TxIn
		for j := len(ins) - 1; j >= 0; j-- {
			if n == 0 {
				return errors.New("missing spend record")
			}
			n--
			s := spent[n]
			op := ins[j].PreviousOutPoint
			if err := c.add(coin{OutPoint: op, Amount: s.Amount, BlockHeight: s.Height,
				IsCoinBase: s.IsCoinBase, PkScript: s.PkScript}, block.Height()); err != nil {
				return err
			}
		}
	}
	if n != 0 {
		return errors.New("extra spend records")
	}
	return nil
}

// writeUndo is a logical encoding. No private database key, bucket name,
// serialized database value or directory entry is copied into an archive.
func writeUndo(w io.Writer, spent []blockchain.SpentTxOut, height int32) error {
	if err := binary.Write(w, order, uint32(len(spent))); err != nil {
		return err
	}
	size := 0
	for _, s := range spent {
		size += 15 + len(s.PkScript)
		if size > maxJournal || s.Height <= 0 || s.Height > height || s.Amount < 0 || s.Amount > btcutil.MaxSatoshi ||
			txscript.IsUnspendable(s.PkScript) {
			return errors.New("invalid or oversized spend journal")
		}
		var b [15]byte
		order.PutUint32(b[:], uint32(s.Height))
		order.PutUint64(b[4:], uint64(s.Amount))
		if s.IsCoinBase {
			b[12] = 1
		}
		order.PutUint16(b[13:], uint16(len(s.PkScript)))
		if _, err := w.Write(b[:]); err != nil {
			return err
		}
		if _, err := w.Write(s.PkScript); err != nil {
			return err
		}
	}
	return nil
}

func readUndo(r io.Reader, b *btcutil.Block) ([]blockchain.SpentTxOut, error) {
	var n uint32
	if err := binary.Read(r, order, &n); err != nil {
		return nil, err
	}
	var want int
	for _, tx := range b.MsgBlock().Transactions[1:] {
		want += len(tx.TxIn)
	}
	if uint64(want) != uint64(n) {
		return nil, errors.New("incorrect spend count")
	}
	spent := make([]blockchain.SpentTxOut, want)
	var size int
	for i := range spent {
		var row [15]byte
		if _, err := io.ReadFull(r, row[:]); err != nil {
			return nil, err
		}
		length := int(order.Uint16(row[13:]))
		size += 15 + length
		if size > maxJournal || row[12] > 1 || length > txscript.MaxScriptSize {
			return nil, errors.New("invalid spend encoding")
		}
		spent[i] = blockchain.SpentTxOut{Height: int32(order.Uint32(row[:])), Amount: int64(order.Uint64(row[4:])),
			IsCoinBase: row[12] == 1, PkScript: make([]byte, length)}
		if _, err := io.ReadFull(r, spent[i].PkScript); err != nil {
			return nil, err
		}
	}
	return spent, nil
}

type history struct {
	mirror *compact.Revision
	proof
	coins *coins
	block *btcutil.Block
	spent []blockchain.SpentTxOut
}

// inspect also accepts an earlier export height on a more recent verifier.
// The independently obtained proof binds the anchor, entire rollback
// interval and the actual end state after native replay.
func inspect(ctx context.Context, db database.DB, p *chaincfg.Params, height int32) (*history, error) {
	c, tip, err := readState(ctx, db, p)
	if err != nil {
		return nil, err
	}
	if height == 0 {
		height = tip.Tip.Height
	}
	base := height - replayBlocks
	if height < replayBlocks+chaincfg.GetExpiryParams(p).ExpiryCommitmentEnableAtHeight ||
		height > tip.Tip.Height || tip.Tip.Height-height > maxRewind {
		return nil, errors.New("snapshot needs 288 retained successors after an active commitment and a recent source tip")
	}
	h := &history{proof: proof{Network: p.Net, Genesis: *p.GenesisHash}, coins: c}
	var hasMirror bool
	if err := db.View(func(tx database.Tx) error {
		hasMirror = compact.HasTestMirror(tx)
		if !hasMirror && CheckUnmanaged(tx) != nil {
			return errors.New("missing mirror for managed source")
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if hasMirror {
		rev, err := auditMirror(ctx, db, p, c, tip)
		if err != nil {
			return nil, err
		}
		h.mirror = &rev
	}
	digest := sha256.New()
	current, total := tip.Tip, tip.TotalTxns
	var parentRoot [32]byte
	for current.Height >= base {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		block, spent, err := activeBlock(db, current.Height)
		if err != nil {
			return nil, fmt.Errorf("read retained block %d: %w", current.Height, err)
		}
		if *block.Hash() != current.Hash {
			return nil, errors.New("broken active block linkage")
		}
		if current.Height == height {
			if current == tip.Tip {
				h.End = tip
			} else {
				h.End, err = c.measure(ctx, p, current, total)
				if err != nil {
					return nil, err
				}
				if h.End.Root != parentRoot {
					return nil, errors.New("end commitment mismatch")
				}
			}
		}
		if current.Height <= height {
			digest.Write(current.Hash[:])
			if err := writeUndo(digest, spent, current.Height); err != nil {
				return nil, err
			}
		}
		if current.Height == base {
			h.Base, err = c.measure(ctx, p, current, total)
			if err != nil {
				return nil, err
			}
			if h.Base.Root != parentRoot {
				return nil, errors.New("base commitment mismatch")
			}
			h.Undo = [32]byte(digest.Sum(nil))
			h.block, h.spent = block, spent
			return h, nil
		}
		cb := block.Transactions()[0]
		version, root, ok := expiryindex.ExtractExpiryCommitment(cb)
		if !ok || version != expiryindex.ExpiryCommitmentVersion || expiryindex.CountExpiryCommitments(cb) != 1 {
			return nil, errors.New("missing or ambiguous retained expiry commitment")
		}
		parentRoot = root
		count := uint64(len(block.Transactions()))
		if total <= count {
			return nil, errors.New("invalid cumulative transaction count")
		}
		total -= count
		if err := c.undo(block, spent); err != nil {
			return nil, err
		}
		current = compact.Tip{Height: current.Height - 1, Hash: block.MsgBlock().Header.PrevBlock}
	}
	return nil, errors.New("missing base block")
}
