// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestNodeAddressValidation(t *testing.T) {
	networks := []*chaincfg.Params{&chaincfg.ObtcRegTestParams, &chaincfg.ObtcTestNetParams, &chaincfg.ObtcMainNetParams, &chaincfg.ObtcMainNet72hParams}
	for _, params := range networks {
		t.Run(params.Name, func(t *testing.T) {
			s := &rpcServer{cfg: rpcserverConfig{ChainParams: params}}
			validate := func(address string) btcjson.ValidateAddressChainResult {
				t.Helper()
				result, err := handleValidateAddress(s, btcjson.NewValidateAddressCmd(address), nil)
				require.NoError(t, err)
				return result.(btcjson.ValidateAddressChainResult)
			}
			for _, addr := range queryDestinations(t, params) {
				name := addr.EncodeAddress()
				t.Run(name, func(t *testing.T) {
					got := validate(name)
					require.True(t, got.IsValid)
					require.Equal(t, name, got.Address)
					var script, witness bool
					var version int32
					switch addr.(type) {
					case *btcutil.AddressScriptHash:
						script = true
					case *btcutil.AddressWitnessPubKeyHash:
						witness = true
					case *btcutil.AddressWitnessScriptHash:
						witness, script = true, true
					case *btcutil.AddressTaproot:
						witness, version = true, 1
					}
					require.Equal(t, btcjson.Bool(script), got.IsScript)
					require.Equal(t, btcjson.Bool(witness), got.IsWitness)
					if witness {
						require.Equal(t, btcjson.Int32(version), got.WitnessVersion)
						require.Equal(t, btcjson.String(hex.EncodeToString(addr.ScriptAddress())), got.WitnessProgram)
						require.Equal(t, got, validate(strings.ToUpper(name)))
					} else {
						require.Nil(t, got.WitnessVersion)
						require.Nil(t, got.WitnessProgram)
					}
				})
			}
			invalid := []string{"", "invalid"}
			for _, other := range networks {
				if other == params {
					continue
				}
				for _, addr := range queryDestinations(t, other) {
					invalid = append(invalid, addr.EncodeAddress())
				}
			}
			for _, address := range invalid {
				got := validate(address)
				data, err := json.Marshal(got)
				require.NoError(t, err)
				require.JSONEq(t, `{"isvalid":false}`, string(data), address)
			}
		})
	}
}

func TestAddressSearchNetwork(t *testing.T) {
	s, _, _ := addressRPCFixture(t)
	local := queryDestinations(t, s.cfg.ChainParams)[2]
	script, err := txscript.PayToAddrScript(local)
	require.NoError(t, err)
	msg := wire.NewMsgTx(2)
	msg.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 1}, nil, nil))
	msg.AddTxOut(wire.NewTxOut(42, script))
	s.cfg.AddrIndex.AddUnconfirmedTx(btcutil.NewTx(msg), blockchain.NewUtxoViewpoint())
	cmd := &btcjson.SearchRawTransactionsCmd{Address: local.String(), Verbose: btcjson.Int(0)}
	got, err := handleSearchRawTransactions(s, cmd, nil)
	require.NoError(t, err)
	require.Len(t, got, 1)
	// The address index stores the address type and hash. An identical
	// payload under another network prefix must not select these rows.
	other, err := btcutil.NewAddressWitnessPubKeyHash(local.ScriptAddress(), &chaincfg.ObtcTestNetParams)
	require.NoError(t, err)
	cmd.Address = other.String()
	got, err = handleSearchRawTransactions(s, cmd, nil)
	requireQueryCode(t, err, btcjson.ErrRPCInvalidAddressOrKey)
	require.Nil(t, got)
}
