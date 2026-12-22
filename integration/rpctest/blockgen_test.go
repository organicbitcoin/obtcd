// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package rpctest

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/stretchr/testify/require"
)

func TestCreateBlockParentTime(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	address, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), params)
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(address)
	require.NoError(t, err)
	genesis := btcutil.NewBlock(params.GenesisBlock)
	genesis.SetHeight(0)
	for _, parent := range []*btcutil.Block{nil, genesis} {
		first, err := CreateBlock(parent, nil, BlockVersion, time.Time{}, address, nil, params)
		require.NoError(t, err)
		require.Equal(t, int32(1), first.Height())
		header := first.MsgBlock().Header
		require.Equal(t, *params.GenesisHash, header.PrevBlock)
		require.Equal(t, params.GenesisBlock.Header.Timestamp.Add(time.Second), header.Timestamp)
		outputs := first.MsgBlock().Transactions[0].TxOut
		require.Len(t, outputs, 1)
		require.Equal(t, script, outputs[0].PkScript)
		require.Equal(t, blockchain.CalcBlockSubsidy(1, params), outputs[0].Value)

		when := header.Timestamp.Add(5 * time.Minute)
		second, err := CreateBlock(first, nil, 7, when, address, nil, params)
		require.NoError(t, err)
		require.Equal(t, int32(2), second.Height())
		require.Equal(t, *first.Hash(), second.MsgBlock().Header.PrevBlock)
		require.Equal(t, when, second.MsgBlock().Header.Timestamp)
		require.Equal(t, int32(7), second.MsgBlock().Header.Version)
	}
}
