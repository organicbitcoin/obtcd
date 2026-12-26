// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"fmt"
	"net/http"
	"strings"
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

func TestChainStatisticsAndTips(t *testing.T) {
	hash := chainhash.Hash{0x75}
	id := replyJSON(t, hash.String())
	stats := `{"time":2,"txcount":123,"window_block_count":0,"window_final_block_hash":` + id + `}`
	client := scriptedRPC(t,
		rpcStep{"getchaintxstats", `[]`, stats},
		rpcStep{"getchaintxstats", `[0]`, stats},
		rpcStep{"getchaintxstats", `[0,` + id + `]`, stats},
		rpcStep{"getchaintips", `[]`, `[{"hash":` + id + `,"height":0,"branchlen":0,"status":"active"}]`},
		rpcStep{"getdifficulty", `[]`, `1.25`},
		rpcStep{"verifychain", `[]`, `true`},
		rpcStep{"verifychain", `[0]`, `false`},
		rpcStep{"verifychain", `[1,2]`, `true`},
	)
	all, err := client.GetChainTxStats()
	require.NoError(t, err)
	require.EqualValues(t, 123, all.TxCount)
	window, err := client.GetChainTxStatsNBlocks(0)
	require.NoError(t, err)
	require.Equal(t, all, window)
	at, err := client.GetChainTxStatsNBlocksBlockHash(0, hash)
	require.NoError(t, err)
	require.Equal(t, all, at)
	tips, err := client.GetChainTips()
	require.NoError(t, err)
	require.Len(t, tips, 1)
	require.Equal(t, at.WindowFinalBlockHash, tips[0].Hash)
	require.Equal(t, "active", tips[0].Status)
	difficulty, err := client.GetDifficulty()
	require.NoError(t, err)
	require.Equal(t, 1.25, difficulty)
	ok, err := client.VerifyChain()
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = client.VerifyChainLevel(0)
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = client.VerifyChainBlocks(1, 2)
	require.NoError(t, err)
	require.True(t, ok)
}

func TestIncompleteChainStatistics(t *testing.T) {
	id := replyJSON(t, chainhash.Hash{}.String())
	for _, raw := range []string{`null`, `[null]`, `[{"hash":"ff","status":"active"}]`,
		`[{"hash":` + id + `,"height":-1,"status":"active"}]`, `[{"hash":` + id + `}]`} {
		got, err := FutureGetChainTipsResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, got)
	}
	for _, raw := range []string{`null`, `{}`, `{"time":1,"txcount":1,"window_block_count":1,"window_final_block_hash":"01"}`} {
		stats, err := FutureGetChainTxStatsResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, stats)
	}
	_, err := FutureVerifyChainResult(snapshotResult(`null`)).Receive()
	require.Error(t, err)
	_, err = FutureGetDifficultyResult(snapshotResult(`null`)).Receive()
	require.Error(t, err)
}

func TestChainTipsSnapshot(t *testing.T) {
	id := chainhash.Hash{0xab}.String()
	other := chainhash.Hash{0xcd}.String()
	active := fmt.Sprintf(`{"hash":%q,"height":3,"branchlen":0,"status":"active"}`, id)
	fork := fmt.Sprintf(`{"hash":%q,"height":4,"branchlen":2,"status":"valid-fork"}`, other)
	decode := func(rows ...string) error {
		t.Helper()
		tips, err := FutureGetChainTipsResult(snapshotResult("[" + strings.Join(rows, ",") + "]")).Receive()
		if err != nil {
			require.Nil(t, tips)
		} else {
			require.Len(t, tips, len(rows))
		}
		return err
	}
	require.NoError(t, decode(fork, active))
	require.NoError(t, decode(active, strings.Replace(fork, "valid-fork", "unknown", 1)))
	require.Error(t, decode())
	require.Error(t, decode(fork))
	require.Error(t, decode(active, strings.Replace(active, id, other, 1)))
	require.Error(t, decode(active, strings.Replace(fork, other, strings.ToUpper(id), 1)))
	require.Error(t, decode(strings.Replace(active, `"height":3,`, "", 1)))
	require.Error(t, decode(strings.Replace(active, `"branchlen":0`, `"branchlen":null`, 1)))
	require.Error(t, decode(strings.Replace(active, `"branchlen":0`, `"branchlen":1`, 1)))
	for _, length := range []string{"-1", "0", "5"} {
		require.Error(t, decode(active, strings.Replace(fork, `"branchlen":2`, `"branchlen":`+length, 1)))
	}
}

func TestStatisticsRequestIdentity(t *testing.T) {
	id := chainhash.Hash{0xab}
	hash := replyJSON(t, id.String())
	upper := strings.ToUpper(hash)
	other := replyJSON(t, chainhash.Hash{0xcd}.String())
	window := `{"time":2,"txcount":123,"window_block_count":1`
	c := scriptedRPC(t,
		rpcStep{"getblockstats", "[" + hash + "]", `{"height":0,"blockhash":` + other + "}"},
		rpcStep{"getblockstats", "[" + upper + "]", `{"height":0,"blockhash":` + hash + "}"},
		rpcStep{"getblockstats", "[" + hash + "]", `{}`},
		rpcStep{"getblockstats", "[" + hash + `,["blockhash"]]`, `{"blockhash":""}`},
		rpcStep{"getblockstats", "[" + hash + `,["avgfee"]]`, `{"avgfee":null}`},
		rpcStep{"getblockstats", "[" + hash + `,["avgfee"]]`, `{"avgfee":0}`},
		rpcStep{"getchaintxstats", "[1," + hash + "]", window + `,"window_final_block_hash":` + other + "}"},
		rpcStep{"getchaintxstats", "[1," + hash + "]", window + "}"},
	)
	_, err := c.GetBlockStats(id, nil)
	require.ErrorContains(t, err, "different block")
	_, err = c.GetBlockStats(strings.ToUpper(id.String()), nil)
	require.NoError(t, err)
	for _, fields := range []*[]string{nil, {"blockhash"}, {"avgfee"}} {
		got, err := c.GetBlockStats(id, fields)
		require.Error(t, err)
		require.Nil(t, got)
	}
	fields := []string{"avgfee"}
	future := c.GetBlockStatsAsync(id, &fields)
	fields[0] = "height"
	got, err := future.Receive()
	require.NoError(t, err)
	require.Zero(t, got.AverageFee)
	stats, err := c.GetChainTxStatsNBlocksBlockHash(1, id)
	require.ErrorContains(t, err, "different block")
	require.Nil(t, stats)
	// Older backends omit the optional final block identifier.
	_, err = c.GetChainTxStatsNBlocksBlockHash(1, id)
	require.NoError(t, err)
}

func TestBlockStatHeights(t *testing.T) {
	hash := replyJSON(t, chainhash.Hash{0xab}.String())
	c := scriptedRPC(t,
		rpcStep{"getblockstats", "[17]", `{"height":16,"blockhash":` + hash + "}"},
		rpcStep{"getblockstats", `[0,["height"]]`, `{"height":1}`},
		rpcStep{"getblockstats", `[17,["height"]]`, `{"height":17}`},
		rpcStep{"getblockstats", `[17,["avgfee"]]`, `{"avgfee":0}`},
		rpcStep{"getblockstats", "[" + hash + `,["height"]]`, `{"height":-1}`},
	)
	stats, err := c.GetBlockStats(int32(17), nil)
	require.ErrorContains(t, err, "height")
	require.Nil(t, stats)
	heights := []string{"height"}
	stats, err = c.GetBlockStats(uint64(0), &heights)
	require.ErrorContains(t, err, "height")
	require.Nil(t, stats)
	h := int64(17)
	future := c.GetBlockStatsAsync(&h, &heights)
	h++
	stats, err = future.Receive()
	require.NoError(t, err)
	require.EqualValues(t, 17, stats.Height)
	stats, err = c.GetBlockStats(17, &[]string{"avgfee"})
	require.NoError(t, err)
	require.Zero(t, stats.AverageFee)
	stats, err = c.GetBlockStats(chainhash.Hash{0xab}, &heights)
	require.ErrorContains(t, err, "height")
	require.Nil(t, stats)
	for _, input := range []any{(*int)(nil), false, 1.5} {
		stats, err = c.GetBlockStats(input, nil)
		require.ErrorIs(t, err, ErrInvalidParam)
		require.Nil(t, stats)
	}
}

func TestStatisticsWindowCounts(t *testing.T) {
	for _, raw := range []string{
		`{"time":2,"txcount":-1,"window_block_count":0}`,
		`{"time":2,"txcount":12,"window_block_count":-1}`,
		`{"time":2,"txcount":12,"window_block_count":1,"window_tx_count":-1}`,
		`{"time":2,"txcount":12,"window_block_count":1,"window_tx_count":13}`,
		`{"time":2,"txcount":12,"window_block_count":1,"window_final_block_height":-1}`,
	} {
		stats, err := FutureGetChainTxStatsResult(snapshotResult(raw)).Receive()
		require.Error(t, err, raw)
		require.Nil(t, stats)
	}

	// Independent futures share a transport and can complete out of order.
	// An unspecified window uses the backend's default.
	c := newPostClient(t, true, func(req *http.Request) (*http.Response, error) {
		return postResponse(`[
			{"id":4,"result":{"time":2,"txcount":8,"window_block_count":5}},
			{"id":2,"result":{"time":2,"txcount":7,"window_block_count":2}},
			{"id":3,"result":{"height":2}},
			{"id":1,"result":{"time":2,"txcount":7,"window_block_count":2}}
		]`), nil
	})
	zero := c.GetChainTxStatsNBlocksAsync(0)
	at := c.GetChainTxStatsNBlocksBlockHashAsync(2, chainhash.Hash{8})
	block := c.GetBlockStatsAsync(3, &[]string{"height"})
	all := c.GetChainTxStatsAsync()
	require.NoError(t, c.Send())
	a, err := all.Receive()
	require.NoError(t, err)
	require.EqualValues(t, 5, a.WindowBlockCount)
	w, err := at.Receive()
	require.NoError(t, err)
	require.EqualValues(t, 2, w.WindowBlockCount)
	b, err := block.Receive()
	require.ErrorContains(t, err, "height")
	require.Nil(t, b)
	z, err := zero.Receive()
	require.ErrorContains(t, err, "window")
	require.Nil(t, z)
}
