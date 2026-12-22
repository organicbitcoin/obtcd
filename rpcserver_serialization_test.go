// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/mining"
	"github.com/stretchr/testify/require"
)

type captureSubmission struct {
	rpcserverSyncManager
	submitted *btcutil.Block
	orphan    bool
	err       error
}

func (m *captureSubmission) SubmitBlock(block *btcutil.Block, _ blockchain.BehaviorFlags) (bool, error) {
	m.submitted = block
	return m.orphan, m.err
}

func requireRPCDecodeError(t *testing.T, err error) {
	t.Helper()
	var rpcErr *btcjson.RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, btcjson.ErrRPCDeserialization, rpcErr.Code)
}

func TestRPCSingleBlock(t *testing.T) {
	s := newPreviewRPC(t, 109, 0)
	capture := &captureSubmission{}
	s.cfg.SyncMgr = capture
	template, err := s.cfg.Generator.NewBlockTemplate(nil)
	require.NoError(t, err)
	raw, err := btcutil.NewBlock(template.Block).Bytes()
	require.NoError(t, err)
	data := hex.EncodeToString(raw)
	propose := func(data string) (interface{}, error) {
		return handleGetBlockTemplateProposal(s, &btcjson.TemplateRequest{Mode: "proposal", Data: data})
	}
	submit := func(data string) (interface{}, error) {
		return handleSubmitBlock(s, btcjson.NewSubmitBlockCmd(data, nil), nil)
	}

	result, err := propose(data)
	require.NoError(t, err)
	require.Nil(t, result)
	result, err = submit(data)
	require.NoError(t, err)
	require.Nil(t, result)
	require.NotNil(t, capture.submitted)
	got, err := capture.submitted.Bytes()
	require.NoError(t, err)
	require.Equal(t, raw, got)
	capture.orphan = true
	result, err = submit(data)
	require.NoError(t, err)
	require.Nil(t, result, "queued orphan submissions retain the RPC success response")
	capture.orphan = false
	capture.err = blockchain.RuleError{ErrorCode: blockchain.ErrDuplicateBlock, Description: "block not accepted"}
	result, err = submit(data)
	require.NoError(t, err)
	require.Equal(t, "rejected: block not accepted", result)
	capture.err = errors.New("block processing interrupted")
	result, err = submit(data)
	require.Nil(t, result)
	requireQueryCode(t, err, btcjson.ErrRPCVerify)
	capture.err = nil
	capture.submitted = nil

	for name, input := range map[string]string{
		"truncated":    data[:len(data)-2],
		"trailing":     data + "00",
		"concatenated": data + data,
	} {
		t.Run("proposal/"+name, func(t *testing.T) {
			_, err := propose(input)
			requireRPCDecodeError(t, err)
		})
		t.Run("submit/"+name, func(t *testing.T) {
			_, err := submit(input)
			require.Nil(t, capture.submitted)
			requireRPCDecodeError(t, err)
		})
	}
}

func TestRPCSingleTransaction(t *testing.T) {
	s := newPreviewRPC(t, 109, 0)
	tmpl, err := s.cfg.Generator.NewBlockTemplate(nil)
	require.NoError(t, err)
	coinbase := btcutil.NewTx(tmpl.Block.Transactions[0])
	for _, version := range []string{"legacy", "witness"} {
		if version == "witness" {
			mining.AddWitnessCommitment(coinbase, []*btcutil.Tx{coinbase})
		}
		var buf bytes.Buffer
		require.NoError(t, coinbase.MsgTx().Serialize(&buf))
		data := hex.EncodeToString(buf.Bytes())
		reply, err := handleDecodeRawTransaction(s, btcjson.NewDecodeRawTransactionCmd(data), nil)
		require.NoError(t, err)
		require.Equal(t, coinbase.MsgTx().TxHash().String(), reply.(btcjson.TxRawDecodeResult).Txid)
		for name, input := range map[string]string{
			"truncated":    data[:len(data)-2],
			"trailing":     data + "00",
			"concatenated": data + data,
		} {
			t.Run(version+"/"+name, func(t *testing.T) {
				_, err := handleDecodeRawTransaction(s, btcjson.NewDecodeRawTransactionCmd(input), nil)
				requireRPCDecodeError(t, err)
				_, err = handleSendRawTransaction(s, &btcjson.SendRawTransactionCmd{HexTx: input}, nil)
				requireRPCDecodeError(t, err)
				_, err = handleTestMempoolAccept(s, btcjson.NewTestMempoolAcceptCmd([]string{data, input}, 0), nil)
				requireRPCDecodeError(t, err)
			})
		}
	}
}
