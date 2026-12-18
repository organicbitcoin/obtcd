// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func queryDestinations(t *testing.T, p *chaincfg.Params) []btcutil.Address {
	t.Helper()
	short, long := bytes.Repeat([]byte{0x42}, 20), bytes.Repeat([]byte{0x23}, 32)
	pkh, err := btcutil.NewAddressPubKeyHash(short, p)
	require.NoError(t, err)
	sh, err := btcutil.NewAddressScriptHashFromHash(short, p)
	require.NoError(t, err)
	wpkh, err := btcutil.NewAddressWitnessPubKeyHash(short, p)
	require.NoError(t, err)
	wsh, err := btcutil.NewAddressWitnessScriptHash(long, p)
	require.NoError(t, err)
	tr, err := btcutil.NewAddressTaproot(long, p)
	require.NoError(t, err)
	return []btcutil.Address{pkh, sh, wpkh, wsh, tr}
}

func TestRawOutputRoundTrip(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	s := &rpcServer{cfg: rpcserverConfig{ChainParams: params}}
	hash := chainhash.Hash{0x42}
	inputs := []btcjson.TransactionInput{{Txid: hash.String(), Vout: 3}}
	for _, addr := range queryDestinations(t, params) {
		script, err := txscript.PayToAddrScript(addr)
		require.NoError(t, err)
		class := txscript.GetScriptClass(script)
		t.Run(class.String(), func(t *testing.T) {
			name := addr.EncodeAddress()
			cmd := btcjson.NewCreateRawTransactionCmd(inputs, map[string]float64{name: 0.00000029}, nil)
			raw, err := handleCreateRawTransaction(s, cmd, nil)
			require.NoError(t, err)
			tx := decodeTxHex(t, raw.(string)).MsgTx()
			require.Len(t, tx.TxIn, 1)
			require.Equal(t, wire.OutPoint{Hash: hash, Index: 3}, tx.TxIn[0].PreviousOutPoint)
			require.Empty(t, tx.TxIn[0].SignatureScript)
			require.EqualValues(t, wire.MaxTxInSequenceNum, tx.TxIn[0].Sequence)
			require.Len(t, tx.TxOut, 1)
			require.Equal(t, wire.NewTxOut(29, script), tx.TxOut[0])
			result, err := handleDecodeRawTransaction(s, btcjson.NewDecodeRawTransactionCmd(raw.(string)), nil)
			require.NoError(t, err)
			decoded := result.(btcjson.TxRawDecodeResult)
			require.Equal(t, tx.TxHash().String(), decoded.Txid)
			require.Equal(t, name, decoded.Vout[0].ScriptPubKey.Address)
			encoded := hex.EncodeToString(script)
			result, err = handleDecodeScript(s, btcjson.NewDecodeScriptCmd(encoded), nil)
			require.NoError(t, err)
			info := result.(btcjson.DecodeScriptResult)
			require.Equal(t, name, info.Address)
			require.Equal(t, []string{name}, info.Addresses)
			require.Equal(t, class.String(), info.Type)
			require.EqualValues(t, 1, info.ReqSigs)
			if class == txscript.ScriptHashTy {
				require.Empty(t, info.P2sh)
			} else {
				wrapped, err := btcutil.NewAddressScriptHash(script, params)
				require.NoError(t, err)
				require.Equal(t, wrapped.EncodeAddress(), info.P2sh)
			}
		})
	}
}

func TestRawOutputLimits(t *testing.T) {
	p := &chaincfg.ObtcRegTestParams
	s := &rpcServer{cfg: rpcserverConfig{ChainParams: p}}
	addrs := queryDestinations(t, p)
	a, b := addrs[0].String(), addrs[1].String()
	inputs := []btcjson.TransactionInput{{Txid: chainhash.Hash{1}.String()}, {Txid: chainhash.Hash{2}.String(), Vout: 7}}
	submit := func(amounts map[string]float64, lock *int64) (interface{}, error) {
		return handleCreateRawTransaction(s, btcjson.NewCreateRawTransactionCmd(inputs, amounts, lock), nil)
	}
	const maxCoins = float64(btcutil.MaxSatoshi) / btcutil.SatoshiPerBitcoin
	for _, tc := range []struct {
		name   string
		amount float64
		total  bool
	}{
		{"zero", 0, false},
		{"negative", -1, false},
		{"rounds-to-zero", 0.000000004, false},
		{"fractional-satoshi", 0.000000015, false},
		{"nonfinite", math.NaN(), false},
		{"infinity", math.Inf(1), false},
		{"one-over", maxCoins + 0.00000001, false},
		{"sum-over", maxCoins, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			amounts := map[string]float64{a: tc.amount}
			if tc.total {
				amounts[b] = 0.00000001
			}
			got, err := submit(amounts, nil)
			requireQueryCode(t, err, btcjson.ErrRPCType)
			require.Nil(t, got)
		})
	}
	for _, lock := range []int64{0, 1, math.MaxUint32} {
		raw, err := submit(map[string]float64{a: maxCoins - 0.00000001, b: 0.00000001}, &lock)
		require.NoError(t, err)
		tx := decodeTxHex(t, raw.(string)).MsgTx()
		require.Equal(t, uint32(lock), tx.LockTime)
		seq := uint32(wire.MaxTxInSequenceNum)
		if lock != 0 {
			seq--
		}
		require.Len(t, tx.TxIn, 2)
		for _, in := range tx.TxIn {
			require.Equal(t, seq, in.Sequence)
		}
		require.Len(t, tx.TxOut, 2)
		require.EqualValues(t, btcutil.MaxSatoshi, tx.TxOut[0].Value+tx.TxOut[1].Value)
	}
	for _, lock := range []int64{-1, math.MaxUint32 + 1} {
		_, err := submit(map[string]float64{a: 1}, &lock)
		requireQueryCode(t, err, btcjson.ErrRPCInvalidParameter)
	}
	for _, addr := range queryDestinations(t, &chaincfg.ObtcTestNetParams) {
		_, err := submit(map[string]float64{addr.String(): 1}, nil)
		requireQueryCode(t, err, btcjson.ErrRPCInvalidAddressOrKey)
	}
	_, err := submit(map[string]float64{"bad": 1}, nil)
	requireQueryCode(t, err, btcjson.ErrRPCInvalidAddressOrKey)
	inputs[1].Txid = "zz"
	_, err = submit(map[string]float64{a: 1}, nil)
	requireQueryCode(t, err, btcjson.ErrRPCDecodeHexString)
}

func TestDecodeScriptEdges(t *testing.T) {
	s := &rpcServer{cfg: rpcserverConfig{ChainParams: &chaincfg.ObtcRegTestParams}}
	decode := func(data string) (interface{}, error) {
		return handleDecodeScript(s, btcjson.NewDecodeScriptCmd(data), nil)
	}
	_, err := decode("zz")
	requireQueryCode(t, err, btcjson.ErrRPCDecodeHexString)
	odd, err := decode("1")
	require.NoError(t, err)
	full, err := decode("01")
	require.NoError(t, err)
	require.Equal(t, full, odd)
	require.Contains(t, full.(btcjson.DecodeScriptResult).Asm, "[error]")
	empty, err := decode("")
	require.NoError(t, err)
	require.Equal(t, txscript.NonStandardTy.String(), empty.(btcjson.DecodeScriptResult).Type)
}

// Exercise decimal RPC inputs near both ends of the value range without
// deriving the test input from the amount conversion under test.
func TestRawOutputDecimalPrecision(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	s := &rpcServer{cfg: rpcserverConfig{ChainParams: params}}
	addr := queryDestinations(t, params)[0].String()
	inputs := []btcjson.TransactionInput{{Txid: chainhash.Hash{0x42}.String()}}
	for step := int64(1); step < btcutil.MaxSatoshi; step *= 2 {
		for _, value := range []int64{step, btcutil.MaxSatoshi - step, btcutil.MaxSatoshi - step + 1} {
			str := fmt.Sprintf("%d.%08d", value/1e8, value%1e8)
			amount, err := strconv.ParseFloat(str, 64)
			require.NoError(t, err)
			cmd := btcjson.NewCreateRawTransactionCmd(inputs, map[string]float64{addr: amount}, nil)
			raw, err := handleCreateRawTransaction(s, cmd, nil)
			require.NoError(t, err, str)
			got := decodeTxHex(t, raw.(string)).MsgTx()
			require.Equal(t, value, got.TxOut[0].Value, str)
		}
	}
}
