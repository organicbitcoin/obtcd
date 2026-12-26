// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package btcutil_test

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
)

// Vary both the wire lengths and encoding within one block. The contents
// here are only used to compare serialized transaction boundaries.
func mixedBlock(n int) *wire.MsgBlock {
	block := new(wire.MsgBlock)
	for i := 0; i < n; i++ {
		tx := wire.NewMsgTx(2)
		input := wire.NewTxIn(&wire.OutPoint{Index: uint32(i)}, nil, nil)
		if i%2 == 1 {
			input.Witness = wire.TxWitness{[]byte{1, 2}, bytes.Repeat([]byte{3}, i%5+1)}
		}
		tx.AddTxIn(input)
		tx.AddTxOut(wire.NewTxOut(int64(10_000+i), bytes.Repeat([]byte{0x51}, 1+i%7)))
		block.Transactions = append(block.Transactions, tx)
	}
	return block
}

// A caller may request one transaction, serialize the block for storage
// and only later need all transactions. The cached objects and byte ranges
// must match what a full read of the same block would produce.
func TestBlockSparseAccess(t *testing.T) {
	for _, positions := range [][]int{{0}, {1}, {2, 0}, {3, 1, 4}} {
		t.Run(fmt.Sprint(positions), func(t *testing.T) {
			msg := mixedBlock(5)
			b := btcutil.NewBlock(msg)
			cached := make(map[int]*btcutil.Tx)
			for _, i := range positions {
				tx, err := b.Tx(i)
				if err != nil {
					t.Fatal(err)
				}
				cached[i] = tx
			}
			if _, err := b.Bytes(); err != nil {
				t.Fatal(err)
			}
			for i, tx := range b.Transactions() {
				if old := cached[i]; old != nil && tx != old {
					t.Fatalf("replaced cached transaction %d", i)
				}
				id, err := b.TxHash(i)
				if err != nil {
					t.Fatal(err)
				}
				want := msg.Transactions[i]
				if tx.Index() != i || *id != want.TxHash() || *tx.WitnessHash() != want.WitnessHash() {
					t.Fatalf("transaction %d does not match the serialized slot", i)
				}
			}
		})
	}
}
