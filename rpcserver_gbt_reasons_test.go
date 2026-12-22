// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/hex"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Pin the machine-readable proposal results separately from diagnostic text.
func TestGBTRejectionReasons(t *testing.T) {
	for code, want := range map[blockchain.ErrorCode]string{
		blockchain.ErrDuplicateBlock:               "duplicate",
		blockchain.ErrBlockTooBig:                  "bad-blk-length",
		blockchain.ErrBlockWeightTooHigh:           "bad-blk-weight",
		blockchain.ErrBlockVersionTooOld:           "bad-version",
		blockchain.ErrInvalidTime:                  "bad-time",
		blockchain.ErrTimeTooOld:                   "time-too-old",
		blockchain.ErrTimeTooNew:                   "time-too-new",
		blockchain.ErrDifficultyTooLow:             "bad-diffbits",
		blockchain.ErrUnexpectedDifficulty:         "bad-diffbits",
		blockchain.ErrHighHash:                     "high-hash",
		blockchain.ErrBadMerkleRoot:                "bad-txnmrklroot",
		blockchain.ErrBadCheckpoint:                "bad-checkpoint",
		blockchain.ErrForkTooOld:                   "fork-too-old",
		blockchain.ErrCheckpointTimeTooOld:         "checkpoint-time-too-old",
		blockchain.ErrNoTransactions:               "bad-txns-none",
		blockchain.ErrNoTxInputs:                   "bad-txns-noinputs",
		blockchain.ErrNoTxOutputs:                  "bad-txns-nooutputs",
		blockchain.ErrTxTooBig:                     "bad-txns-size",
		blockchain.ErrBadTxOutValue:                "bad-txns-outputvalue",
		blockchain.ErrDuplicateTxInputs:            "bad-txns-dupinputs",
		blockchain.ErrBadTxInput:                   "bad-txns-badinput",
		blockchain.ErrMissingTxOut:                 "bad-txns-missinginput",
		blockchain.ErrUnfinalizedTx:                "bad-txns-unfinalizedtx",
		blockchain.ErrDuplicateTx:                  "bad-txns-duplicate",
		blockchain.ErrOverwriteTx:                  "bad-txns-overwrite",
		blockchain.ErrImmatureSpend:                "bad-txns-maturity",
		blockchain.ErrSpendTooHigh:                 "bad-txns-highspend",
		blockchain.ErrBadFees:                      "bad-txns-fees",
		blockchain.ErrTooManySigOps:                "high-sigops",
		blockchain.ErrFirstTxNotCoinbase:           "bad-txns-nocoinbase",
		blockchain.ErrMultipleCoinbases:            "bad-txns-multicoinbase",
		blockchain.ErrBadCoinbaseScriptLen:         "bad-cb-length",
		blockchain.ErrBadCoinbaseValue:             "bad-cb-value",
		blockchain.ErrMissingCoinbaseHeight:        "bad-cb-height",
		blockchain.ErrBadCoinbaseHeight:            "bad-cb-height",
		blockchain.ErrScriptMalformed:              "bad-script-malformed",
		blockchain.ErrScriptValidation:             "bad-script-validate",
		blockchain.ErrUnexpectedWitness:            "unexpected-witness",
		blockchain.ErrInvalidWitnessCommitment:     "bad-witness-nonce-size",
		blockchain.ErrWitnessCommitmentMismatch:    "bad-witness-merkle-match",
		blockchain.ErrBadExpiryCommitmentMissing:   "bad-expiry-commitment-missing",
		blockchain.ErrBadExpiryCommitmentDuplicate: "bad-expiry-commitment-duplicate",
		blockchain.ErrBadExpiryCommitmentFormat:    "bad-expiry-commitment-format",
		blockchain.ErrBadExpiryCommitmentMismatch:  "bad-expiry-commitment-mismatch",
		blockchain.ErrMultipleReapTx:               "bad-reap-multiple",
		blockchain.ErrBadReapPrefix:                "bad-reap-prefix",
		blockchain.ErrPreviousBlockUnknown:         "prev-blk-not-found",
		blockchain.ErrInvalidAncestorBlock:         "bad-prevblk",
		blockchain.ErrPrevBlockNotBest:             "inconclusive-not-best-prvblk",
	} {
		t.Run(code.String(), func(t *testing.T) {
			err := blockchain.RuleError{ErrorCode: code, Description: "block-specific details"}
			require.Equal(t, want, chainErrToGBTErrString(err))
		})
	}
	unknown := blockchain.RuleError{ErrorCode: 10000, Description: "unrecognized rule"}
	require.Equal(t, "rejected: unrecognized rule", chainErrToGBTErrString(unknown))
	require.Equal(t, "rejected: unavailable", chainErrToGBTErrString(errors.New("unavailable")))
}

func TestGBTReapProposal(t *testing.T) {
	s := newPreviewRPC(t, 144, 4)
	template, err := s.cfg.Generator.NewBlockTemplate(nil)
	require.NoError(t, err)
	require.EqualValues(t, 145, template.Height)
	require.Len(t, template.Block.Transactions, 2)
	tx := template.Block.Transactions[1]
	require.Len(t, tx.TxIn, 4)
	view, err := s.cfg.Chain.FetchUtxoView(btcutil.NewTx(tx))
	require.NoError(t, err)
	params := reap.DefaultREAPParamsForNet(s.cfg.ChainParams, reap.SortModeStrict)
	part := func(inputs []*wire.TxIn) *wire.MsgTx {
		t.Helper()
		plan := reap.REAPPlan{Height: template.Height}
		for _, in := range inputs {
			plan.Inputs = append(plan.Inputs, in.PreviousOutPoint)
		}
		subset, err := reap.BuildBlueprint(plan, view, params)
		require.NoError(t, err)
		return subset
	}
	before := readExpiryForkState(t, s)
	for _, tc := range []struct {
		name, reason string
		code         blockchain.ErrorCode
		txs          []*wire.MsgTx
	}{
		{"two subsets", "bad-reap-multiple", blockchain.ErrMultipleReapTx, []*wire.MsgTx{part(tx.TxIn[:2]), part(tx.TxIn[2:])}},
		{"second subset only", "bad-reap-prefix", blockchain.ErrBadReapPrefix, []*wire.MsgTx{part(tx.TxIn[1:])}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := template.Block.Copy()
			msg.Transactions = append(msg.Transactions[:1], tc.txs...)
			if tc.code == blockchain.ErrBadReapPrefix {
				// The omitted one-satoshi input is no longer folded into the fee.
				msg.Transactions[0].TxOut[0].Value--
			}
			reason := proposeExpiryBlock(t, s, msg)
			main, orphan, err := s.cfg.Chain.ProcessBlock(btcutil.NewBlock(msg), blockchain.BFNoPoWCheck)
			var rule blockchain.RuleError
			require.ErrorAs(t, err, &rule)
			require.Equal(t, tc.code, rule.ErrorCode, rule.Description)
			require.False(t, main || orphan)
			require.Equal(t, before, readExpiryForkState(t, s))
			require.Equal(t, tc.reason, reason)
		})
	}
	// A temporary index fault is an RPC error, and the same proposal
	// succeeds once the database view is consistent again.
	block := btcutil.NewBlock(template.Block)
	raw, err := block.Bytes()
	require.NoError(t, err)
	cmd := &btcjson.GetBlockTemplateCmd{Request: &btcjson.TemplateRequest{Mode: "proposal", Data: hex.EncodeToString(raw)}}
	restore := removeOrderedCandidate(t, s, 0)
	result, err := handleGetBlockTemplate(s, cmd, nil)
	restore()
	require.Nil(t, result)
	var rpcErr *btcjson.RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, btcjson.ErrRPCVerify, rpcErr.Code)
	result, err = handleGetBlockTemplate(s, cmd, nil)
	require.NoError(t, err)
	require.Nil(t, result)
	require.Equal(t, before, readExpiryForkState(t, s))
	processExpiryBlock(t, s, template.Block, true)
	result, err = handleGetBlockTemplate(s, cmd, nil)
	require.NoError(t, err)
	require.Equal(t, "bad-prevblk", result)
}
