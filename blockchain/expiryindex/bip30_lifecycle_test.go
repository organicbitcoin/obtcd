// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex_test

import (
	"context"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// TestBIP30RewardLifecycle follows both surviving rewards into two successive
// REAPs. The sparse blocks exercise the index and transaction input rules only,
// without validating signatures, proof of work or intervening chain history.
func TestBIP30RewardLifecycle(t *testing.T) {
	t.Run("continuous", func(t *testing.T) { testBIP30RewardLifecycle(t, false) })
	t.Run("rebuilt", func(t *testing.T) { testBIP30RewardLifecycle(t, true) })
}

func testBIP30RewardLifecycle(t *testing.T, rebuild bool) {
	params := &chaincfg.ObtcMainNetParams
	expiry := chaincfg.GetExpiryParams(params)
	db, live, history := expiryindex.BIP30LifecycleFixture(t, rebuild)
	connect := func(b *btcutil.Block) error {
		return db.Update(func(tx database.Tx) error {
			return live.ConnectBlock(tx, b, nil)
		})
	}
	view := blockchain.NewUtxoViewpoint()
	for _, b := range history {
		if !rebuild {
			require.NoError(t, connect(b))
		}
		view.AddTxOuts(b.Transactions()[0], b.Height())
	}

	// The two replacements reverse the order of the original rewards.
	tip := history[3]
	var want []blockchain.ReapPrefixCandidate
	var scripts [][]byte
	for _, b := range history[2:] {
		tx := b.Transactions()[0]
		want = append(want, blockchain.ReapPrefixCandidate{
			OutPoint:  wire.OutPoint{Hash: *tx.Hash()},
			ExpiryKey: expiry.CalculateExpiryKey(b.Height()),
			Amount:    5_000_000_000,
		})
		scripts = append(scripts, tx.MsgTx().TxOut[0].PkScript)
	}
	require.NotEqual(t, scripts[0], scripts[1])

	checkIndex := func(h int32) (expiryindex.AccumulatorSnapshot, []blockchain.ReapPrefixCandidate) {
		t.Helper()
		expected := expiryindex.BIP30LifecycleSnapshot(tip, want)
		got, err := live.GetAccumulatorSnapshot()
		require.NoError(t, err)
		require.Equal(t, expected, got)
		stats, err := live.AuditStats()
		require.NoError(t, err)
		require.Equal(t, len(want), stats.TotalUTXOs)
		// Read one more than expected so a stale key cannot hide at the tail.
		q, err := live.ReapPrefixCandidates(h, len(want)+1)
		require.NoError(t, err)
		require.Equal(t, want, q)
		return expected, q
	}
	checkRule := func(err error, code blockchain.ErrorCode) {
		t.Helper()
		var rule blockchain.RuleError
		require.ErrorAs(t, err, &rule)
		require.Equal(t, code, rule.ErrorCode)
	}

	p := reap.DefaultREAPParamsForNet(params, reap.SortModeStrict)
	h := chaincfg.ObtcMainNetActivationHeight
	for round, refund := range []int64{3_500_000_000, 2_450_000_000} {
		before, q := checkIndex(h)

		// Expiry first takes effect at activation. For the refunds it
		// takes effect exactly one expiry window after their creation.
		for i, coin := range q {
			utxo := view.LookupEntry(coin.OutPoint)
			require.NotNil(t, utxo)
			require.Equal(t, coin.Amount, utxo.Amount())
			ordinary := wire.NewMsgTx(2)
			ordinary.AddTxIn(wire.NewTxIn(&coin.OutPoint, nil, nil))
			ordinary.AddTxOut(wire.NewTxOut(coin.Amount-10_000, utxo.PkScript()))
			tx := btcutil.NewTx(ordinary)
			if round == 0 {
				mature := history[i+2].Height() + int32(params.CoinbaseMaturity)
				_, err := blockchain.CheckTransactionInputs(tx, mature-1, view, params)
				checkRule(err, blockchain.ErrImmatureSpend)
				_, err = blockchain.CheckTransactionInputs(tx, mature, view, params)
				require.NoError(t, err)
			}
			fee, err := blockchain.CheckTransactionInputs(tx, h-1, view, params)
			require.NoError(t, err)
			require.Equal(t, int64(10_000), fee)
			_, err = blockchain.CheckTransactionInputs(tx, h, view, params)
			checkRule(err, blockchain.ErrBadTxInput)
		}

		plan, err := reap.SelectPrefixCandidates(context.Background(), h, q, p)
		require.NoError(t, err)
		tx, final, _, err := reap.BuildBudgetedBlueprint(plan, view, p, blockchain.MaxBlockWeight)
		require.NoError(t, err)
		require.NotNil(t, tx)
		msg := tx.MsgTx()
		require.Len(t, msg.TxIn, 2)
		require.Len(t, msg.TxOut, 3) // Two refunds and the REAP marker.
		for i, coin := range q {
			require.Equal(t, coin.OutPoint, msg.TxIn[i].PreviousOutPoint)
			require.Equal(t, refund, msg.TxOut[i].Value)
		}
		require.ElementsMatch(t, scripts, [][]byte{msg.TxOut[0].PkScript, msg.TxOut[1].PkScript})
		tax, err := blockchain.CheckTransactionInputs(tx, h, view, params)
		require.NoError(t, err)
		require.Equal(t, q[0].Amount+q[1].Amount-2*refund, tax)
		require.Equal(t, tax, final.TaxTotal)
		require.Equal(t, 2*refund, final.RefundTotal)

		// Moving a satoshi between beneficiaries preserves the total
		// refund but must fail per-script validation.
		bad := msg.Copy()
		bad.TxOut[0].Value--
		bad.TxOut[1].Value++
		_, err = blockchain.CheckTransactionInputs(btcutil.NewTx(bad), h, view, params)
		checkRule(err, blockchain.ErrBadTxOutValue)

		wrong := before
		wrong.Root[0] ^= 1
		err = connect(bip30ReapBlock(h, wrong, tx))
		checkRule(err, blockchain.ErrBadExpiryCommitmentMismatch)
		checkIndex(h)

		tip = bip30ReapBlock(h, before, tx)
		require.NoError(t, connect(tip))
		for _, in := range msg.TxIn {
			view.LookupEntry(in.PreviousOutPoint).Spend()
		}
		view.AddTxOuts(tx, h)
		key := expiry.CalculateExpiryKey(h)
		for i := range want {
			want[i] = blockchain.ReapPrefixCandidate{
				OutPoint:  wire.OutPoint{Hash: *tx.Hash(), Index: uint32(i)},
				ExpiryKey: key,
				Amount:    refund,
			}
		}
		h = int32(key)
		premature, err := live.ReapPrefixCandidates(h-1, len(want)+1)
		require.NoError(t, err)
		require.Empty(t, premature)
	}
	checkIndex(h)
}

// The coinbase has just the pre-state commitment, so the two refunds are
// the only new spendable outputs in the projected block.
func bip30ReapBlock(height int32, before expiryindex.AccumulatorSnapshot, tx *btcutil.Tx) *btcutil.Block {
	coinbase := wire.NewMsgTx(1)
	script := []byte{3, byte(height), byte(height >> 8), byte(height >> 16)}
	coinbase.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 0xffffffff}, script, nil))
	coinbase.AddTxOut(wire.NewTxOut(0, expiryindex.BuildExpiryCommitmentScript(before.Root)))
	block := btcutil.NewBlock(&wire.MsgBlock{
		Header: wire.BlockHeader{
			PrevBlock: before.TipHash,
			MerkleRoot: blockchain.CalcMerkleRoot([]*btcutil.Tx{
				btcutil.NewTx(coinbase), tx,
			}, false),
		},
		Transactions: []*wire.MsgTx{coinbase, tx.MsgTx()},
	})
	block.SetHeight(height)
	return block
}
