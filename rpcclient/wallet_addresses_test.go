// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

func TestWalletAddressNetworks(t *testing.T) {
	net := &chaincfg.ObtcRegTestParams
	local, err := btcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), net)
	require.NoError(t, err)
	foreign, err := btcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.ObtcTestNetParams)
	require.NoError(t, err)
	id := replyJSON(t, foreign.EncodeAddress())
	client := scriptedRPC(t,
		rpcStep{"getnewaddress", `[""]`, id},
		rpcStep{"getrawchangeaddress", `[""]`, id},
		rpcStep{"getaccountaddress", `["acct"]`, id},
		rpcStep{"addwitnessaddress", `["script"]`, id},
		rpcStep{"addmultisigaddress", `[1,[],"acct"]`, id},
		rpcStep{"getaddressesbyaccount", `["acct"]`, fmt.Sprintf(`[%q,%s]`, local.EncodeAddress(), id)},
	)
	client.chainParams = net
	check := func(addr btcutil.Address, err error) {
		t.Helper()
		require.Error(t, err)
		require.Nil(t, addr)
	}
	check(client.GetNewAddress(""))
	check(client.GetRawChangeAddress(""))
	check(client.GetAccountAddress("acct"))
	check(client.AddWitnessAddress("script"))
	check(client.AddMultisigAddress(1, nil, "acct"))
	rows, err := client.GetAddressesByAccount("acct")
	require.Error(t, err)
	require.Nil(t, rows)
}

func TestWalletAddressVariants(t *testing.T) {
	net := &chaincfg.ObtcRegTestParams
	legacy := rpcAddress(t)
	witness, err := btcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), net)
	require.NoError(t, err)
	first := replyJSON(t, legacy.EncodeAddress())
	second := replyJSON(t, witness.EncodeAddress())
	client := scriptedRPC(t,
		rpcStep{"getnewaddress", `["acct"]`, first},
		rpcStep{"getnewaddress", `["","bech32"]`, second},
		rpcStep{"getrawchangeaddress", `["acct"]`, first},
		rpcStep{"getrawchangeaddress", `["","bech32"]`, second},
		rpcStep{"getaccountaddress", `["acct"]`, first},
		rpcStep{"addwitnessaddress", `[` + first + `]`, second},
		rpcStep{"getaddressesbyaccount", `["acct"]`, `[` + first + `,` + second + `]`},
		rpcStep{"getaddressesbyaccount", `["empty"]`, `[]`},
	)
	client.chainParams = net
	address := func(got btcutil.Address, err error) btcutil.Address {
		t.Helper()
		require.NoError(t, err)
		return got
	}
	require.Equal(t, legacy, address(client.GetNewAddress("acct")))
	require.Equal(t, witness, address(client.GetNewAddressType("", "bech32")))
	require.Equal(t, legacy, address(client.GetRawChangeAddress("acct")))
	require.Equal(t, witness, address(client.GetRawChangeAddressType("", "bech32")))
	require.Equal(t, legacy, address(client.GetAccountAddress("acct")))
	require.Equal(t, witness, address(client.AddWitnessAddress(legacy.EncodeAddress())))
	addrs, err := client.GetAddressesByAccount("acct")
	require.NoError(t, err)
	require.Equal(t, []btcutil.Address{legacy, witness}, addrs)
	empty, err := client.GetAddressesByAccount("empty")
	require.NoError(t, err)
	require.Equal(t, []btcutil.Address{}, empty)
}

func TestWalletAddressMetadata(t *testing.T) {
	addr := rpcAddress(t)
	encoded := replyJSON(t, addr.EncodeAddress())
	client := scriptedRPC(t,
		rpcStep{"getaddressinfo", `[` + encoded + `]`, `{"address":` + encoded + `,"ismine":false,"embedded":{}}`},
		rpcStep{"validateaddress", `[` + encoded + `]`, `{"isvalid":false}`},
		rpcStep{"validateaddress", `[` + encoded + `]`, `{"isvalid":true,"address":` + encoded + `}`},
		rpcStep{"addmultisigaddress", `[1,[` + encoded + `],"acct"]`, encoded},
		rpcStep{"createmultisig", `[1,[` + encoded + `]]`, `{"address":` + encoded + `,"redeemScript":"51"}`},
	)
	client.chainParams = &chaincfg.ObtcRegTestParams
	info, err := client.GetAddressInfo(addr.EncodeAddress())
	require.NoError(t, err)
	require.Equal(t, addr.EncodeAddress(), info.Address)
	require.NotNil(t, info.Embedded)
	invalid, err := client.ValidateAddress(addr)
	require.NoError(t, err)
	require.False(t, invalid.IsValid)
	valid, err := client.ValidateAddress(addr)
	require.NoError(t, err)
	require.True(t, valid.IsValid)
	require.Equal(t, addr.EncodeAddress(), valid.Address)
	added, err := client.AddMultisigAddress(1, []btcutil.Address{addr}, "acct")
	require.NoError(t, err)
	require.Equal(t, addr, added)
	created, err := client.CreateMultisig(1, []btcutil.Address{addr})
	require.NoError(t, err)
	require.Equal(t, addr.EncodeAddress(), created.Address)
	require.Equal(t, "51", created.RedeemScript)
}

func TestWalletAddressMetadataErrors(t *testing.T) {
	client := scriptedRPC(t)
	for _, addr := range []btcutil.Address{nil, (*btcutil.AddressScriptHash)(nil)} {
		_, err := client.ValidateAddress(addr)
		require.ErrorIs(t, err, ErrInvalidParam)
		_, err = client.AddMultisigAddress(1, []btcutil.Address{addr}, "")
		require.ErrorIs(t, err, ErrInvalidParam)
		_, err = client.CreateMultisig(1, []btcutil.Address{addr})
		require.ErrorIs(t, err, ErrInvalidParam)
	}
	for _, raw := range []string{`null`, `{}`, `{"isvalid":null,"address":null}`} {
		val, err := FutureValidateAddressResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, val)
		info, err := FutureGetAddressInfoResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, info)
		multi, err := FutureCreateMultisigResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, multi)
	}
}
