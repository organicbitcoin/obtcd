// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// The external test imports mining/reap, which itself imports expiryindex.
func BIP30LifecycleFixture(t testing.TB, rebuild bool) (database.DB, *ExpiryIndex, []*btcutil.Block) {
	t.Helper()
	db, index := newBIP30TestIndex(t)
	history := []*btcutil.Block{
		bip30Fixture(t, 91722), bip30Fixture(t, 91812),
		bip30Fixture(t, 91842), bip30Fixture(t, 91880),
	}
	if rebuild {
		tip := history[3]
		utxos := make(map[wire.OutPoint]safetyUTXO)
		for _, b := range history[2:] {
			tx := b.Transactions()[0]
			utxos[wire.OutPoint{Hash: *tx.Hash()}] = safetyUTXO{
				height: b.Height(), amount: tx.MsgTx().TxOut[0].Value,
			}
		}
		index.chain = &safetyMockChain{
			bestHeight: tip.Height(),
			blocks:     map[int32]*btcutil.Block{tip.Height(): tip},
			utxos:      utxos,
		}
		if err := index.fastRebuildFromUTXO(tip.Height()); err != nil {
			t.Fatal(err)
		}
	}
	return db, index, history
}

// BIP30LifecycleSnapshot builds the expected root from the surviving outputs
// alone, without consulting the index or replaying add/remove operations.
func BIP30LifecycleSnapshot(tip *btcutil.Block, coins []blockchain.ReapPrefixCandidate) AccumulatorSnapshot {
	mh := NewMuHash()
	for _, coin := range coins {
		mh.Add(computeEntryData(&coin.OutPoint, coin.ExpiryKey))
	}
	return AccumulatorSnapshot{
		TipHash: *tip.Hash(), TipHeight: tip.Height(), Root: mh.Digest(),
	}
}
