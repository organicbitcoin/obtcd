// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

func cacheBIP30Block(t *testing.T, height int32) *btcutil.Block {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("expiryindex/testdata/bip30-%d.hex", height))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := hex.DecodeString(string(bytes.Join(bytes.Fields(data), nil)))
	if err != nil {
		t.Fatal(err)
	}
	block, err := btcutil.NewBlockFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	block.SetHeight(height)
	return block
}

func TestUtxoCacheBIP30Overwrite(t *testing.T) {
	for _, pair := range []struct{ first, repeat int32 }{{91722, 91880}, {91812, 91842}} {
		first := cacheBIP30Block(t, pair.first)
		repeat := cacheBIP30Block(t, pair.repeat)
		op := wire.OutPoint{Hash: *first.Transactions()[0].Hash()}
		if op.Hash != *repeat.Transactions()[0].Hash() {
			t.Fatal("expected duplicate coinbases")
		}

		for _, test := range []struct {
			name                      string
			persist, warm, disconnect bool
		}{
			{name: "cold", persist: true},
			{name: "warm", persist: true, warm: true},
			{name: "unflushed"},
			{name: "disconnect", persist: true, disconnect: true},
		} {
			t.Run(fmt.Sprintf("%d/%s", pair.repeat, test.name), func(t *testing.T) {
				db := syntheticUTXODatabase(t, 0)
				cache := newUtxoCache(db, 1<<20)
				flush := func(block *btcutil.Block, view *UtxoViewpoint) {
					t.Helper()
					state := &BestState{Hash: *block.Hash()}
					err := db.Update(func(tx database.Tx) error {
						if err := cache.writeCache(tx, state); err != nil {
							return err
						}
						return dbPutUtxoView(tx, view)
					})
					if err != nil {
						t.Fatal(err)
					}
					cache.finishFlush(state)
				}
				if err := cache.addTxOut(op, first.MsgBlock().Transactions[0].TxOut[0], true, first.Height()); err != nil {
					t.Fatal(err)
				}
				if test.persist {
					flush(first, nil)
				}
				if test.warm {
					if _, err := cache.fetchEntries([]wire.OutPoint{op}); err != nil {
						t.Fatal(err)
					}
				}

				// Supply the unrelated transaction's input in block 91880.
				// This exercises cache and undo processing, not validation.
				var undo []SpentTxOut
				for _, tx := range repeat.Transactions()[1:] {
					for _, in := range tx.MsgTx().TxIn {
						out := wire.NewTxOut(1, []byte{0x51})
						if err := cache.addTxOut(in.PreviousOutPoint, out, false, 1); err != nil {
							t.Fatal(err)
						}
						undo = append(undo, SpentTxOut{Amount: out.Value, PkScript: out.PkScript, Height: 1})
					}
				}
				if err := cache.replayBlock(repeat, undo, nil); err != nil {
					t.Fatal(err)
				}
				entry, _ := cache.cachedEntries.get(op)
				if entry == nil || entry.IsSpent() || entry.BlockHeight() != repeat.Height() {
					t.Fatalf("expected replacement at %d, got %v", repeat.Height(), entry)
				}
				var size uint64
				for _, m := range cache.cachedEntries.maps {
					for _, e := range m {
						size += e.memoryUsage()
					}
				}
				if cache.totalEntryMemory != size {
					t.Errorf("cache accounts for %d bytes, want %d", cache.totalEntryMemory, size)
				}

				if test.disconnect {
					// As in disconnectBlock, flush before writing the undo view.
					// A coinbase overwrite has no spent input to restore.
					view := NewUtxoViewpoint()
					if err := view.disconnectTransactions(db, repeat, undo); err != nil {
						t.Fatal(err)
					}
					flush(first, view)
				} else {
					// Spend the replacement before the next flush.
					if err := cache.addTxIn(&wire.TxIn{PreviousOutPoint: op}, nil); err != nil {
						t.Fatal(err)
					}
					flush(repeat, nil)
				}
				reopened := newUtxoCache(db, 1<<20)
				entries, err := reopened.fetchEntries([]wire.OutPoint{op})
				if err != nil {
					t.Fatal(err)
				}
				if entries[0] != nil {
					t.Fatalf("coinbase at height %d reappeared on disk", entries[0].BlockHeight())
				}
			})
		}
	}
}

// A different block at the same height with the same coinbase still takes
// the ordinary fresh-output path. A nil DB also guards against added reads.
func TestUtxoCacheBIP30DifferentBlock(t *testing.T) {
	msg := cacheBIP30Block(t, 91842).MsgBlock()
	msg.Header.Nonce++
	block := btcutil.NewBlock(msg)
	block.SetHeight(91842)
	cache := newUtxoCache(nil, 1<<20)
	if err := cache.replayBlock(block, nil, nil); err != nil {
		t.Fatal(err)
	}
	op := wire.OutPoint{Hash: *block.Transactions()[0].Hash()}
	entry, _ := cache.cachedEntries.get(op)
	if entry == nil || !entry.isFresh() {
		t.Fatal("unrelated block received historical overwrite handling")
	}
}
