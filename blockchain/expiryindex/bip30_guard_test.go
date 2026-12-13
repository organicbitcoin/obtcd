// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestBIP30OverwriteGuards(t *testing.T) {
	for _, pair := range []struct{ first, repeat, other int32 }{
		{91812, 91842, 91880}, {91722, 91880, 91842},
	} {
		t.Run(fmt.Sprint(pair.repeat), func(t *testing.T) {
			first := bip30FullBlock(t, pair.first)
			repeat := bip30FullBlock(t, pair.repeat)
			other := bip30FullBlock(t, pair.other)
			op, height, ok := blockchain.BIP30Overwrite(repeat)
			require.True(t, ok)
			require.Equal(t, pair.first, height)
			require.Equal(t, wire.OutPoint{Hash: *first.Transactions()[0].Hash()}, op)
			_, _, ok = blockchain.BIP30Overwrite(first)
			require.False(t, ok)

			header := repeat.MsgBlock().Header
			changed := header
			changed.Nonce++
			for _, tc := range []struct {
				name     string
				height   int32
				header   wire.BlockHeader
				coinbase *wire.MsgTx
			}{
				{"wrong-height", pair.first, header, first.MsgBlock().Transactions[0]},
				{"other-exception-height", pair.other, header, first.MsgBlock().Transactions[0]},
				{"same-height-different-hash", pair.repeat, changed, first.MsgBlock().Transactions[0]},
				{"wrong-coinbase", pair.repeat, header, other.MsgBlock().Transactions[0]},
				{"missing-coinbase", pair.repeat, header, nil},
			} {
				t.Run(tc.name, func(t *testing.T) {
					msg := wire.NewMsgBlock(&tc.header)
					if tc.coinbase != nil {
						require.NoError(t, msg.AddTransaction(tc.coinbase))
					}
					block := btcutil.NewBlock(msg)
					block.SetHeight(tc.height)
					_, _, ok := blockchain.BIP30Overwrite(block)
					require.False(t, ok)
				})
			}

			for _, params := range []*chaincfg.Params{&chaincfg.ObtcRegTestParams, &chaincfg.ObtcTestNetParams} {
				t.Run(params.Name, func(t *testing.T) {
					db, idx := newBIP30TestIndex(t)
					require.NoError(t, db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, first, nil) }))
					idx.params = params
					mh := NewMuHash()
					before := mh.Serialize()
					require.NoError(t, db.Update(func(tx database.Tx) error {
						return idx.removeBIP30Contribution(tx, repeat, mh)
					}))
					require.Equal(t, before, mh.Serialize())
					require.Nil(t, readBIP30Meta(t, db, keyBIP30Checked))
				})
			}

			for name, invalid := range map[string][]byte{
				"bad-length": {1}, "wrong-expiry": encodeExpiryKey(uint64(pair.repeat) + 362880),
			} {
				t.Run(name, func(t *testing.T) {
					db, idx := newBIP30TestIndex(t)
					require.NoError(t, db.Update(func(tx database.Tx) error {
						if err := idx.ConnectBlock(tx, first, nil); err != nil {
							return err
						}
						return tx.Metadata().Bucket(bktOutpoint2Expiry).Put(encodeOutPoint(&op), invalid)
					}))
					before, err := idx.GetAccumulatorSnapshot()
					require.NoError(t, err)
					err = db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, repeat, nil) })
					require.ErrorContains(t, err, "unexpected expiry mapping")
					after, err := idx.GetAccumulatorSnapshot()
					require.NoError(t, err)
					require.Equal(t, before, after)
					require.Nil(t, readBIP30Meta(t, db, keyBIP30Checked))
				})
			}
		})
	}
}

// Feed all transactions in the four complete blocks through the index. The
// tracked set is sparse: intervening blocks and inputs from outside this set
// are deliberately absent. This is an offline index test, not chain sync.
func TestBIP30FullBlocksSparseReplay(t *testing.T) {
	db, idx := newBIP30TestIndex(t)
	coins := make(map[wire.OutPoint]safetyUTXO)
	for _, h := range []int32{91722, 91812, 91842, 91880} {
		block := bip30FullBlock(t, h)
		for i, tx := range block.MsgBlock().Transactions {
			if i != 0 {
				for _, in := range tx.TxIn {
					delete(coins, in.PreviousOutPoint)
				}
			}
			for n, out := range tx.TxOut {
				if !txscript.IsUnspendable(out.PkScript) {
					coins[wire.OutPoint{Hash: tx.TxHash(), Index: uint32(n)}] = safetyUTXO{height: h, amount: out.Value}
				}
			}
		}
		require.NoError(t, db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, block, nil) }))
		rebuildDB, rebuilt := newBIP30TestIndex(t)
		rebuilt.chain = &safetyMockChain{bestHeight: h, blocks: map[int32]*btcutil.Block{h: block}, utxos: coins}
		require.NoError(t, rebuilt.fastRebuildFromUTXO(h))
		want, err := rebuilt.GetAccumulatorSnapshot()
		require.NoError(t, err)
		got, err := idx.GetAccumulatorSnapshot()
		require.NoError(t, err)
		require.Equal(t, want, got, "tip %d", h)
		require.Equal(t, scanSafetyRows(t, rebuilt), scanSafetyRows(t, idx))
		queue, err := idx.ReapPrefixCandidates(chaincfg.ObtcMainNetActivationHeight, len(coins)+1)
		require.NoError(t, err)
		require.Len(t, queue, len(coins))
		ref, err := rebuilt.ReapPrefixCandidates(chaincfg.ObtcMainNetActivationHeight, len(coins)+1)
		require.NoError(t, err)
		require.Equal(t, ref, queue)
		for _, coin := range queue {
			require.Equal(t, coins[coin.OutPoint].amount, coin.Amount)
			require.Equal(t, uint64(coins[coin.OutPoint].height)+362880, coin.ExpiryKey)
		}
		_, err = idx.AuditStats()
		require.NoError(t, err)
		var stage []byte
		if h == 91842 {
			stage = []byte{1}
		}
		if h == 91880 {
			stage = []byte{2}
		}
		require.Equal(t, stage, readBIP30Meta(t, db, keyBIP30Checked))
		if h < 91842 {
			// A rebuild from the live set also certifies the initial stage.
			stage = []byte{0}
		}
		require.Equal(t, stage, readBIP30Meta(t, rebuildDB, keyBIP30Checked))
	}
	require.Greater(t, len(coins), 2, "at least one regular output must survive")
}
