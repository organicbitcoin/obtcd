// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func proposeExpiryBlock(t *testing.T, s *rpcServer, msg *wire.MsgBlock) interface{} {
	t.Helper()
	msg.Header.MerkleRoot = blockchain.CalcMerkleRoot(btcutil.NewBlock(msg).Transactions(), false)
	data, err := btcutil.NewBlock(msg).Bytes()
	require.NoError(t, err)
	result, err := handleGetBlockTemplateProposal(s, &btcjson.TemplateRequest{Mode: "proposal", Data: hex.EncodeToString(data)})
	require.NoError(t, err)
	return result
}

// Check the same serialized block through BIP23 and actual connection. The
// height is inferred from the parent, never supplied by a proposal client.
func TestExpiryProposalMatchesConnection(t *testing.T) {
	s := newPreviewRPC(t, 108, 4)
	pre, err := s.cfg.Generator.NewBlockTemplate(nil)
	require.NoError(t, err)
	require.EqualValues(t, 109, pre.Height)
	require.Nil(t, proposeExpiryBlock(t, s, pre.Block))
	processExpiryBlock(t, s, pre.Block, true)

	for _, height := range []int32{110, 111} {
		template, err := s.cfg.Generator.NewBlockTemplate(nil)
		require.NoError(t, err)
		require.Equal(t, height, template.Height)
		require.NoError(t, s.cfg.Generator.UpdateExtraNonce(template.Block, height, 990))
		cb := template.Block.Transactions[0]
		cb.TxOut[0].PkScript = []byte{txscript.OP_TRUE, txscript.OP_TRUE}
		i := -1
		for j, out := range cb.TxOut {
			if len(out.PkScript) == expiryindex.ExpiryCommitmentScriptLen && bytes.Equal(out.PkScript[2:6], expiryindex.ExpiryCommitmentTag) {
				i = j
			}
		}
		require.Positive(t, i)
		before := readExpiryForkState(t, s)
		for _, tc := range []struct {
			name   string
			mutate func(*wire.MsgTx)
			code   blockchain.ErrorCode
			result string
		}{
			{"missing", func(tx *wire.MsgTx) { tx.TxOut = append(tx.TxOut[:i], tx.TxOut[i+1:]...) }, blockchain.ErrBadExpiryCommitmentMissing, "bad-expiry-commitment-missing"},
			{"truncated", func(tx *wire.MsgTx) { tx.TxOut[i].PkScript = tx.TxOut[i].PkScript[:38] }, blockchain.ErrBadExpiryCommitmentMissing, "bad-expiry-commitment-missing"},
			{"wrong push", func(tx *wire.MsgTx) { tx.TxOut[i].PkScript[1]-- }, blockchain.ErrBadExpiryCommitmentMissing, "bad-expiry-commitment-missing"},
			{"duplicate", func(tx *wire.MsgTx) { tx.AddTxOut(wire.NewTxOut(0, tx.TxOut[i].PkScript)) }, blockchain.ErrBadExpiryCommitmentDuplicate, "bad-expiry-commitment-duplicate"},
			{"version", func(tx *wire.MsgTx) { tx.TxOut[i].PkScript[6]++ }, blockchain.ErrBadExpiryCommitmentFormat, "bad-expiry-commitment-format"},
			{"wrong root", func(tx *wire.MsgTx) { tx.TxOut[i].PkScript[7] ^= 1 }, blockchain.ErrBadExpiryCommitmentMismatch, "bad-expiry-commitment-mismatch"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				msg := template.Block.Copy()
				tc.mutate(msg.Transactions[0])
				result := proposeExpiryBlock(t, s, msg)
				_, _, err := s.cfg.Chain.ProcessBlock(btcutil.NewBlock(msg), blockchain.BFNoPoWCheck)
				var rule blockchain.RuleError
				require.ErrorAs(t, err, &rule)
				require.Equal(t, tc.code, rule.ErrorCode)
				hash := msg.BlockHash()
				_, err = s.cfg.Chain.HeightToHashRange(height, &hash, 1)
				require.ErrorContains(t, err, "not yet validated")
				require.Equal(t, before, readExpiryForkState(t, s))
				require.Equal(t, tc.result, result)
			})
		}
		require.Nil(t, proposeExpiryBlock(t, s, template.Block))
		require.Equal(t, before, readExpiryForkState(t, s))
		processExpiryBlock(t, s, template.Block, true)
	}
}
