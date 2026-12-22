// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

// The mock backend interprets the descriptor. The client must preserve
// the range syntax and return backend-specific address strings in order.
func TestDescriptorRPCs(t *testing.T) {
	client := scriptedRPC(t,
		rpcStep{"getdescriptorinfo", `["sample"]`,
			`{"descriptor":"canonical","checksum":"example","isrange":false,"issolvable":false,"hasprivatekeys":false}`},
		rpcStep{"deriveaddresses", `["single"]`, `["a"]`},
		rpcStep{"deriveaddresses", `["range",0]`, `["b"]`},
		rpcStep{"deriveaddresses", `["range",[3,4]]`, `["c","d"]`},
	)
	info, err := client.GetDescriptorInfo("sample")
	require.NoError(t, err)
	require.Equal(t, "canonical", info.Descriptor)
	require.Equal(t, "example", info.Checksum)
	require.False(t, info.IsRange)
	for _, tc := range []struct {
		input     string
		bounds    *btcjson.DescriptorRange
		addresses btcjson.DeriveAddressesResult
	}{
		{"single", nil, btcjson.DeriveAddressesResult{"a"}},
		{"range", &btcjson.DescriptorRange{Value: 0}, btcjson.DeriveAddressesResult{"b"}},
		{"range", &btcjson.DescriptorRange{Value: []int{3, 4}}, btcjson.DeriveAddressesResult{"c", "d"}},
	} {
		result, err := client.DeriveAddresses(tc.input, tc.bounds)
		require.NoError(t, err)
		require.Equal(t, &tc.addresses, result)
	}
}

func TestIncompleteDescriptorReplies(t *testing.T) {
	for _, raw := range []string{
		`null`, `{}`, `{"descriptor":"sample","isrange":false,"issolvable":false}`,
		`{"descriptor":"sample","isrange":null,"issolvable":false,"hasprivatekeys":false}`,
		`{"isrange":true,"issolvable":false,"hasprivatekeys":false}`,
	} {
		info, err := FutureGetDescriptorInfoResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, info)
	}
	for _, raw := range []string{`null`, `{}`, `["a",null]`, `["a",""]`, `["a",1]`} {
		info, err := FutureDeriveAddressesResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, info)
	}
}
