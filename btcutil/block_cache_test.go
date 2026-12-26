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

// Exercise both encodings and both access orders at the point where
// the block's transaction count changes compact-size width.
func TestBlockEncodingCaches(t *testing.T) {
	for _, count := range []int{1, 252, 253} {
		msg := mixedBlock(count)
		var full, stripped bytes.Buffer
		if err := msg.Serialize(&full); err != nil {
			t.Fatal(err)
		}
		if err := msg.SerializeNoWitness(&stripped); err != nil {
			t.Fatal(err)
		}
		for _, order := range []string{"stripped first", "full first", "from bytes"} {
			t.Run(fmt.Sprintf("%d/%s", count, order), func(t *testing.T) {
				block := btcutil.NewBlock(msg)
				switch order {
				case "stripped first":
					if _, err := block.BytesNoWitness(); err != nil {
						t.Fatal(err)
					}
				case "from bytes":
					var err error
					block, err = btcutil.NewBlockFromBytes(full.Bytes())
					if err != nil {
						t.Fatal(err)
					}
				}
				for round := 0; round < 2; round++ {
					raw, err := block.Bytes()
					if err != nil || !bytes.Equal(raw, full.Bytes()) {
						t.Fatalf("full block round %d: %v", round, err)
					}
					base, err := block.BytesNoWitness()
					if err != nil || !bytes.Equal(base, stripped.Bytes()) {
						t.Fatalf("stripped block round %d: %v", round, err)
					}
					locs, err := block.TxLoc()
					if err != nil || len(locs) != count {
						t.Fatalf("transaction locations: %d, %v", len(locs), err)
					}
					for i, tx := range block.Transactions() {
						loc := locs[i]
						var encoded bytes.Buffer
						if err := tx.MsgTx().Serialize(&encoded); err != nil {
							t.Fatal(err)
						}
						if !bytes.Equal(encoded.Bytes(), raw[loc.TxStart:loc.TxStart+loc.TxLen]) ||
							*tx.Hash() != msg.Transactions[i].TxHash() ||
							*tx.WitnessHash() != msg.Transactions[i].WitnessHash() {
							t.Fatalf("transaction %d changed on round %d", i, round)
						}
					}
				}
			})
		}
	}
}

func TestEmptyBlockTransactionLookup(t *testing.T) {
	b := btcutil.NewBlock(new(wire.MsgBlock))
	if _, err := b.Bytes(); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{0, -1, 1} {
		want := btcutil.OutOfRangeError(fmt.Sprintf("transaction index %d is out of range - max -1", i))
		if tx, err := b.Tx(i); tx != nil || err != want {
			t.Fatalf("Tx(%d) returned %v, %v", i, tx, err)
		}
		if id, err := b.TxHash(i); id != nil || err != want {
			t.Fatalf("TxHash(%d) returned %v, %v", i, id, err)
		}
	}
	if len(b.Transactions()) != 0 {
		t.Fatal("lookup populated an empty block")
	}
}
