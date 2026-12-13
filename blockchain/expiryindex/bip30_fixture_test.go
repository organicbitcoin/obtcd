// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
)

// The four testdata files are the complete Bitcoin blocks, obtained from
// https://blockstream.info/api/block/<hash>/raw and hex encoded. Pin hashes
// independently of the recognition code and check the transaction merkle roots.
var bip30BlockHashes = map[int32]string{
	91722: "00000000000271a2dc26e7667f8419f2e15416dc6955e5a6c6cdf3f2574dd08e",
	91812: "00000000000af0aed4792b1acee3d966af36cf5def14935db8de83d6f9306f2f",
	91842: "00000000000a4d0a398161ffc163c503763b1f4360639393e0e4c8e300e0caec",
	91880: "00000000000743f190a18c5577a3c2d2a1f610ae9601ac046a38084ccb7cd721",
}

func bip30FullBlock(t testing.TB, height int32) *btcutil.Block {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("testdata/bip30-%d.hex", height))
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
	if block.Hash().String() != bip30BlockHashes[height] {
		t.Fatalf("unexpected block %d hash %s", height, block.Hash())
	}
	if err := blockchain.CheckBlockSanity(block, chaincfg.MainNetParams.PowLimit, blockchain.NewMedianTime()); err != nil {
		t.Fatalf("historical block %d: %v", height, err)
	}
	return block
}

// bip30Fixture projects the verified block onto its coinbase for isolated
// index tests. The original header identifies the historical exception.
// This projection is not a block for submission to the validation engine.
func bip30Fixture(t testing.TB, height int32) *btcutil.Block {
	t.Helper()
	msg := bip30FullBlock(t, height).MsgBlock()
	msg.Transactions = msg.Transactions[:1]
	b := btcutil.NewBlock(msg)
	b.SetHeight(height)
	return b
}

func newBIP30TestIndex(t testing.TB) (database.DB, *ExpiryIndex) {
	t.Helper()
	db, cleanup, err := createCoreTestDB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	idx, err := NewExpiryIndex(db, &chaincfg.ObtcMainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Update(idx.Create); err != nil {
		t.Fatal(err)
	}
	if err = idx.Init(); err != nil {
		t.Fatal(err)
	}
	return db, idx
}

func TestBIP30HistoricalFixtures(t *testing.T) {
	for _, pair := range []struct {
		first, repeat int32
		txid          string
	}{
		{91722, 91880, "e3bf3d07d4b0375638d5f1db5255fe07ba2c4cb067cd81b84ee974b6585fb468"},
		{91812, 91842, "d5d27987d2a3dfc724e359870c6644b40e497bdc0589a033220fe15429d88599"},
	} {
		for _, h := range []int32{pair.first, pair.repeat} {
			tx := bip30FullBlock(t, h).Transactions()[0]
			if tx.Hash().String() != pair.txid || len(tx.MsgTx().TxOut) != 1 || tx.MsgTx().TxOut[0].Value != 50*btcutil.SatoshiPerBitcoin {
				t.Fatalf("unexpected coinbase at %d: %s", h, tx.Hash())
			}
		}
	}
}
