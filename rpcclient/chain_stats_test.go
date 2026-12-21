// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

func TestBlockStatSelections(t *testing.T) {
	hash := chainhash.Hash{0x24}
	id := replyJSON(t, hash.String())
	client := scriptedRPC(t,
		rpcStep{"getblockstats", `[0]`, `{"height":0,"blockhash":` + id + `}`},
		rpcStep{"getblockstats", `[` + id + `,["avgfee"]]`, `{"avgfee":12}`},
		rpcStep{"getblockstats", `[` + id + `,[]]`, `{}`},
		rpcStep{"getblockstats", `[` + id + `]`, `null`},
	)
	stats, err := client.GetBlockStats(0, nil)
	require.NoError(t, err)
	require.Equal(t, hash.String(), stats.Hash)
	stats, err = client.GetBlockStats(&hash, &[]string{"avgfee"})
	require.NoError(t, err)
	require.EqualValues(t, 12, stats.AverageFee)
	require.Empty(t, stats.Hash)
	_, err = client.GetBlockStats(hash.String(), &[]string{})
	require.NoError(t, err)
	_, err = client.GetBlockStats(hash, nil)
	require.Error(t, err)
	_, err = FutureGetBlockStatsResult(snapshotResult(`{"blockhash":"ff"}`)).Receive()
	require.Error(t, err)
	for _, selector := range []any{nil, (*chainhash.Hash)(nil)} {
		stats, err := client.GetBlockStats(selector, nil)
		require.ErrorIs(t, err, ErrInvalidParam)
		require.Nil(t, stats)
	}
}
