// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package mempool

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// A chain view can represent an unavailable output with a missing row, a
// nil entry or a spent entry. It can also contain unrelated cached entries.
func TestAdmissionInputView(t *testing.T) {
	h, outputs, err := newPoolHarness(&chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	a := h.newGraphTx(t, 2, outputs...)
	b := h.newGraphTx(t, 1, txOutToSpendableOut(a, 0))
	c := h.newGraphTx(t, 2, txOutToSpendableOut(a, 1))
	tx := h.newGraphTx(t, 1, txOutToSpendableOut(c, 1),
		txOutToSpendableOut(b, 0), txOutToSpendableOut(c, 0))
	inputs := tx.MsgTx().TxIn

	for _, tc := range []struct {
		name    string
		modify  func(*blockchain.UtxoViewpoint)
		missing []*chainhash.Hash
	}{
		{"sparse", func(view *blockchain.UtxoViewpoint) {
			for _, in := range inputs {
				view.RemoveEntry(in.PreviousOutPoint)
			}
		}, []*chainhash.Hash{c.Hash(), b.Hash(), c.Hash()}},
		{"mixed", func(view *blockchain.UtxoViewpoint) {
			view.LookupEntry(inputs[0].PreviousOutPoint).Spend()
			view.Entries()[inputs[1].PreviousOutPoint] = nil
			view.RemoveEntry(inputs[2].PreviousOutPoint)
		}, []*chainhash.Hash{c.Hash(), b.Hash(), c.Hash()}},
		{"one parent two outputs", func(view *blockchain.UtxoViewpoint) {
			view.LookupEntry(inputs[0].PreviousOutPoint).Spend()
			view.Entries()[inputs[2].PreviousOutPoint] = nil
		}, []*chainhash.Hash{c.Hash(), c.Hash()}},
		{"one missing", func(view *blockchain.UtxoViewpoint) {
			view.RemoveEntry(inputs[1].PreviousOutPoint)
		}, []*chainhash.Hash{b.Hash()}},
		{"unrelated cached inputs", func(view *blockchain.UtxoViewpoint) {
			view.AddTxOuts(a, 1)
			view.LookupEntry(wire.OutPoint{Hash: *a.Hash(), Index: 0}).Spend()
			view.Entries()[wire.OutPoint{Hash: *a.Hash(), Index: 1}] = nil
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := h.txPool.cfg
			cfg.FetchUtxoView = func(*btcutil.Tx) (*blockchain.UtxoViewpoint, error) {
				view := blockchain.NewUtxoViewpoint()
				view.AddTxOuts(b, cfg.BestHeight())
				view.AddTxOuts(c, cfg.BestHeight())
				tc.modify(view)
				return view, nil
			}
			pool := New(&cfg)
			before := pool.LastUpdated()
			result, err := pool.CheckMempoolAcceptance(tx)
			require.NoError(t, err)
			require.Equal(t, tc.missing, result.MissingParents)
			require.True(t, pool.IsEmpty())
			require.Equal(t, before, pool.LastUpdated())
			missing, desc, err := pool.MaybeAcceptTransaction(tx, true, true)
			require.NoError(t, err)
			require.Equal(t, tc.missing, missing)
			if len(missing) == 0 {
				require.NotNil(t, desc)
				require.Equal(t, result.TxFee, btcutil.Amount(desc.Fee))
				require.True(t, pool.IsTransactionInPool(tx.Hash()))
				return
			}
			require.Nil(t, desc)
			require.Zero(t, result.TxFee)
			require.Zero(t, result.TxSize)
			// Returned hashes are owned by the caller, even for two
			// different inputs of the same parent.
			*missing[0] = chainhash.Hash{}
			require.Equal(t, tc.missing, result.MissingParents)
			require.Equal(t, *c.Hash(), inputs[0].PreviousOutPoint.Hash)
			require.Equal(t, *b.Hash(), inputs[1].PreviousOutPoint.Hash)
			require.Equal(t, *c.Hash(), inputs[2].PreviousOutPoint.Hash)
			if len(missing) > 1 {
				require.Equal(t, tc.missing[len(missing)-1], missing[len(missing)-1])
			}
			_, err = pool.ProcessTransaction(tx, false, true, 0)
			require.ErrorContains(t, err, "transaction "+tc.missing[0].String())
			code, ok := extractRejectCode(err)
			require.True(t, ok)
			require.Equal(t, wire.RejectDuplicate, code)
			require.True(t, pool.IsEmpty())
			require.Equal(t, before, pool.LastUpdated())
		})
	}
}

// A local view or lock lookup can be retried. Preview and submission
// should agree on the cause and neither may charge relay usage on failure.
func TestAdmissionRetry(t *testing.T) {
	h, outputs, err := newPoolHarness(&chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	tx := h.newGraphTx(t, 1, outputs...)
	original := h.txPool.cfg
	height := original.BestHeight()
	median := original.MedianTimePast().Unix()
	readErr := errors.New("view temporarily unavailable")
	rule := blockchain.RuleError{ErrorCode: blockchain.ErrMissingTxOut, Description: "missing input in chain view"}
	for _, tc := range []struct {
		name                string
		fetchErr, lockErr   error
		lock                *blockchain.SequenceLock
		immature, confirmed bool
		code                wire.RejectCode
	}{
		{name: "view unavailable", fetchErr: readErr},
		{name: "view rule", fetchErr: rule, code: wire.RejectInvalid},
		{name: "lock unavailable", lockErr: readErr},
		{name: "lock rule", lockErr: rule, code: wire.RejectInvalid},
		{name: "lock at next height", lock: &blockchain.SequenceLock{BlockHeight: height + 1, Seconds: median - 1}, code: wire.RejectNonstandard},
		{name: "lock at median time", lock: &blockchain.SequenceLock{BlockHeight: height, Seconds: median}, code: wire.RejectNonstandard},
		{name: "coinbase one block early", immature: true, code: wire.RejectInvalid},
		{name: "already confirmed", confirmed: true, code: wire.RejectDuplicate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := original
			retry := false
			cfg.BestHeight = func() int32 {
				if !retry && tc.immature {
					return height - 1
				}
				return height
			}
			cfg.FetchUtxoView = func(candidate *btcutil.Tx) (*blockchain.UtxoViewpoint, error) {
				if !retry && tc.fetchErr != nil {
					return nil, tc.fetchErr
				}
				view, err := original.FetchUtxoView(candidate)
				if err == nil && !retry && tc.confirmed {
					view.AddTxOuts(candidate, height)
				}
				return view, err
			}
			cfg.CalcSequenceLock = func(*btcutil.Tx, *blockchain.UtxoViewpoint) (*blockchain.SequenceLock, error) {
				if !retry && (tc.lock != nil || tc.lockErr != nil) {
					return tc.lock, tc.lockErr
				}
				return &blockchain.SequenceLock{BlockHeight: height, Seconds: median - 1}, nil
			}
			pool := New(&cfg)
			before := pool.LastUpdated()
			preview, previewErr := pool.CheckMempoolAcceptance(tx)
			require.Nil(t, preview)
			added, submitErr := pool.ProcessTransaction(tx, true, true, 0)
			require.Empty(t, added)
			for _, err := range []error{previewErr, submitErr} {
				require.Error(t, err)
				code, found := extractRejectCode(err)
				require.Equal(t, tc.code != 0, found)
				if found {
					require.Equal(t, tc.code, code)
					var policy RuleError
					require.ErrorAs(t, err, &policy)
				}
				if tc.fetchErr != nil {
					require.ErrorIs(t, err, tc.fetchErr)
				}
				if tc.lockErr != nil {
					require.ErrorIs(t, err, tc.lockErr)
				}
				if tc.immature {
					var chain blockchain.RuleError
					require.ErrorAs(t, err, &chain)
					require.Equal(t, blockchain.ErrImmatureSpend, chain.ErrorCode)
				}
			}
			require.EqualError(t, submitErr, previewErr.Error())
			require.True(t, pool.IsEmpty())
			require.Equal(t, before, pool.LastUpdated())
			require.Zero(t, pool.freeRelay)
			require.Nil(t, pool.CheckSpend(outputs[0].outPoint))

			retry = true
			preview, err := pool.CheckMempoolAcceptance(tx)
			require.NoError(t, err)
			require.Empty(t, preview.MissingParents)
			added, err = pool.ProcessTransaction(tx, true, true, 0)
			require.NoError(t, err)
			require.Len(t, added, 1)
			require.Equal(t, tx.Hash(), added[0].Tx.Hash())
			require.Equal(t, preview.TxFee, btcutil.Amount(added[0].Fee))
			require.True(t, pool.LastUpdated().After(before))
		})
	}
}
