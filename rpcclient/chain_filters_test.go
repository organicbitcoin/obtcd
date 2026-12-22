// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestCommittedFilterVariants(t *testing.T) {
	block := chainhash.Hash{0xca}
	header := chainhash.Hash{0x71}
	id := replyJSON(t, block.String())
	digest := replyJSON(t, header.String())
	response := `{"filter":"00","header":` + digest + `}`
	client := scriptedRPC(t,
		rpcStep{"getcfilter", `[` + id + `,0]`, `"00"`},
		rpcStep{"getcfilterheader", `[` + id + `,0]`, digest},
		rpcStep{"getblockfilter", `[` + id + `]`, response},
		rpcStep{"getblockfilter", `[` + id + `,"basic"]`, response},
	)
	filter, err := client.GetCFilter(&block, wire.GCSFilterRegular)
	require.NoError(t, err)
	require.Equal(t, []byte{0}, filter.Data)
	got, err := client.GetCFilterHeader(&block, wire.GCSFilterRegular)
	require.NoError(t, err)
	require.Equal(t, header, got.PrevFilterHeader)
	result, err := client.GetBlockFilter(block, nil)
	require.NoError(t, err)
	require.Equal(t, header.String(), result.Header)
	require.Equal(t, "00", result.Filter)
	basic := btcjson.FilterTypeBasic
	explicit, err := client.GetBlockFilter(block, &basic)
	require.NoError(t, err)
	require.Equal(t, result, explicit)
	_, err = client.GetCFilter(nil, wire.GCSFilterRegular)
	require.ErrorIs(t, err, ErrInvalidParam)
	_, err = client.GetCFilterHeader(nil, wire.GCSFilterRegular)
	require.ErrorIs(t, err, ErrInvalidParam)
}

func TestIncompleteCommittedFilters(t *testing.T) {
	for _, raw := range []string{`null`, `""`, `"f"`, `"gg"`, `false`} {
		filter, err := FutureGetCFilterResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, filter)
		header, err := FutureGetCFilterHeaderResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, header)
	}
	id := replyJSON(t, chainhash.Hash{}.String())
	for _, raw := range []string{`null`, `{}`, `{"filter":"00","header":"01"}`,
		`{"header":` + id + `}`, `{"header":` + id + `,"filter":"zz"}`} {
		got, err := FutureGetBlockFilterResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, got)
	}
}
