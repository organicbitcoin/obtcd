// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"fmt"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// TestBIP30HistoryRebuildParity tracks only the two duplicated coinbase
// outpoints. The fixtures omit unrelated transactions and intervening blocks.
// Exercise both continuous indexing and resuming from partial UTXO snapshots.
func TestBIP30HistoryRebuildParity(t *testing.T) {
	type output struct {
		op     wire.OutPoint
		height int32
		amount int64
	}
	reward := func(height int32) (*btcutil.Block, output) {
		t.Helper()
		block := bip30Fixture(t, height)
		tx := block.MsgBlock().Transactions[0]
		if len(tx.TxOut) != 1 || tx.TxOut[0].Value != 50*btcutil.SatoshiPerBitcoin {
			t.Fatalf("unexpected coinbase at %d", height)
		}
		op := wire.OutPoint{Hash: tx.TxHash()}
		return block, output{op, height, tx.TxOut[0].Value}
	}

	// The first reward to be created is the last one to be overwritten.
	first, a := reward(91722)
	second, b := reward(91812)
	replaceB, b2 := reward(91842)
	replaceA, a2 := reward(91880)
	if a.op == b.op || a.op != a2.op || b.op != b2.op {
		t.Fatal("historical duplicates do not match their original outpoints")
	}

	_, live := newBIP30TestIndex(t)
	type path struct {
		name string
		idx  *ExpiryIndex
	}
	indexes := []path{{"continuous", live}}
	step := func(block *btcutil.Block, spent []blockchain.SpentTxOut, want ...output) {
		t.Helper()
		h := block.Height()
		// Each checkpoint specifies the entire surviving set in creation
		// order. All creation heights here are distinct, so the scan and
		// the strict prefix must have this same order.
		coins := make(map[wire.OutPoint]safetyUTXO, len(want))
		var rows []ExpiringUTXO
		var queue []blockchain.ReapPrefixCandidate
		for _, coin := range want {
			coins[coin.op] = safetyUTXO{height: coin.height, amount: coin.amount}
			key := live.expiryParams.CalculateExpiryKey(coin.height)
			rows = append(rows, ExpiringUTXO{OutPoint: coin.op, ExpiryKey: key})
			queue = append(queue, blockchain.ReapPrefixCandidate{
				OutPoint: coin.op, ExpiryKey: key, Amount: coin.amount,
			})
		}

		// Rebuild from the expected UTXOs alone, never from a live scan
		// or a copy of the incremental accumulator.
		_, rebuilt := newBIP30TestIndex(t)
		rebuilt.chain = &safetyMockChain{
			bestHeight: h,
			blocks:     map[int32]*btcutil.Block{h: block},
			utxos:      coins,
		}
		if err := rebuilt.fastRebuildFromUTXO(h); err != nil {
			t.Fatalf("rebuild at %d: %v", h, err)
		}
		ref, err := rebuilt.GetAccumulatorSnapshot()
		if err != nil || ref.TipHeight != h || ref.TipHash != *block.Hash() {
			t.Fatalf("rebuild tip at %d: %+v, err=%v", h, ref, err)
		}

		check := func(name string, idx *ExpiryIndex) {
			t.Helper()
			if got := scanSafetyRows(t, idx); !slices.Equal(got, rows) {
				t.Fatalf("%s at %d: scan %+v, want %+v", name, h, got, rows)
			}
			// Ask for one extra entry to expose stale keys even at the tail.
			got, err := idx.ReapPrefixCandidates(
				chaincfg.ObtcMainNetActivationHeight, len(queue)+1,
			)
			if err != nil || !slices.Equal(got, queue) {
				t.Fatalf("%s at %d: prefix %+v, want %+v, err=%v", name, h, got, queue, err)
			}
			snapshot, err := idx.GetAccumulatorSnapshot()
			if err != nil || snapshot.TipHeight != h || snapshot.TipHash != ref.TipHash {
				t.Fatalf("%s at %d: tip %+v, err=%v", name, h, snapshot, err)
			}
			if snapshot.Root != ref.Root {
				t.Errorf("%s at %d: root %x, rebuilt %x", name, h, snapshot.Root, ref.Root)
			}
		}
		check("rebuild", rebuilt)
		for _, p := range indexes {
			name, idx := p.name, p.idx
			if err := idx.db.Update(func(tx database.Tx) error {
				return idx.ConnectBlock(tx, block, spent)
			}); err != nil {
				t.Fatalf("%s connect at %d: %v", name, h, err)
			}
			check(name, idx)
		}
		// Keep the snapshots with one or both originals still outstanding.
		if h < replaceA.Height() {
			indexes = append(indexes, path{fmt.Sprintf("resumed from %d", h), rebuilt})
		}
	}

	step(first, nil, a)
	step(second, nil, a, b)
	step(replaceB, nil, a, b2)
	step(replaceA, nil, b2, a2)

	// Spend the replacements after maturity. A stale accumulator entry
	// can survive an ordinary spend even when both index tables look right.
	spend := func(parent, source *btcutil.Block, coin output,
		h int32) (*btcutil.Block, []blockchain.SpentTxOut, output) {

		t.Helper()
		value := coin.amount - 1000
		block, spent, created := buildSafetyBlock(t, h, *parent.Hash(), false, safetyTxSpec{
			prevOut: coin.op, stxoHeight: coin.height, stxoAmount: coin.amount,
			outputAmounts: []int64{value},
		})
		spent[0].PkScript = source.MsgBlock().Transactions[0].TxOut[0].PkScript
		return block, spent, output{created[0], h, value}
	}
	spendB, spentB, changeB := spend(replaceA, replaceB, b2, 92000)
	step(spendB, spentB, a2, changeB)
	spendA, spentA, changeA := spend(spendB, replaceA, a2, 92001)
	step(spendA, spentA, changeB, changeA)
}
