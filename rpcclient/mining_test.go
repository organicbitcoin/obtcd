// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

func TestGeneratedBlockIDs(t *testing.T) {
	addr := rpcAddress(t)
	want := []*chainhash.Hash{{0x2a}, {0x01}}
	hashes := fmt.Sprintf(`[%q,%q]`, want[0].String(), want[1].String())
	client := scriptedRPC(t,
		rpcStep{"generate", `[2]`, hashes},
		rpcStep{"generatetoaddress", fmt.Sprintf(`[2,%q]`, addr.EncodeAddress()), hashes},
		rpcStep{"generatetoaddress", fmt.Sprintf(`[2,%q,0]`, addr.EncodeAddress()), `[]`},
	)
	got, err := client.Generate(2)
	require.NoError(t, err)
	require.Equal(t, want, got)
	got, err = client.GenerateToAddress(2, addr, nil)
	require.NoError(t, err)
	require.Equal(t, want, got)
	// Exhausting the attempt limit can produce fewer blocks than requested.
	attempts := int64(0)
	got, err = client.GenerateToAddress(2, addr, &attempts)
	require.NoError(t, err)
	require.Equal(t, []*chainhash.Hash{}, got)
	for _, invalid := range []btcutil.Address{nil, (*btcutil.AddressScriptHash)(nil)} {
		_, err := client.GenerateToAddress(1, invalid, nil)
		require.ErrorIs(t, err, ErrInvalidParam)
	}
}

func TestIncompleteGeneratedBlockIDs(t *testing.T) {
	id := replyJSON(t, chainhash.Hash{0x2a}.String())
	for _, raw := range []string{`null`, `[null]`, `["ab"]`, `[` + id + `,""]`, `[` + id + `,null]`} {
		got, err := FutureGenerateResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, got)
		got, err = FutureGenerateToAddressResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, got)
	}
}
