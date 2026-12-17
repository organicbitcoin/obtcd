package mempool

import (
	"slices"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
)

func TestRawMempoolVerboseDependencies(t *testing.T) {
	h, outputs, err := newPoolHarness(&chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	add := func(inputs []spendableOutput, n uint32) *btcutil.Tx {
		t.Helper()
		tx, err := h.CreateSignedTx(inputs, n, 1000, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.txPool.ProcessTransaction(tx, false, true, 0); err != nil {
			t.Fatal(err)
		}
		return tx
	}

	// Two non-adjacent inputs spend different outputs of the same parent.
	parent := add(outputs, 3)
	other := add([]spendableOutput{txOutToSpendableOut(parent, 1)}, 1)
	child := add([]spendableOutput{
		txOutToSpendableOut(parent, 0),
		txOutToSpendableOut(other, 0),
		txOutToSpendableOut(parent, 2),
	}, 1)
	check := func(tx *btcutil.Tx, want ...string) {
		t.Helper()
		entry := h.txPool.RawMempoolVerbose()[tx.Hash().String()]
		if entry == nil || entry.Depends == nil {
			t.Fatal("missing entry or dependency array")
		}
		if !slices.Equal(entry.Depends, want) {
			t.Fatalf("depends = %v, want %v", entry.Depends, want)
		}
	}
	check(parent)
	check(child, parent.Hash().String(), other.Hash().String())

	// Confirmation removes only the confirmed direct dependency.
	h.chain.utxos.AddTxOuts(parent, h.chain.BestHeight()+1)
	h.txPool.RemoveTransaction(parent, false)
	check(other)
	check(child, other.Hash().String())
}
