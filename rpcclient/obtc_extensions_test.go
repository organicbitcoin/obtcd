// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/stretchr/testify/require"
)

func TestExpiryRPCRequests(t *testing.T) {
	id := strings.Repeat("10", 32)
	cursor := id + ":4294967295"
	start, end, maxItems := int32(12), int32(144), 20
	minAmount := int64(9007199254740993)
	page := btcjson.ListExpiringResult{
		TipHash: id,
		ExpiringUTXOs: []btcjson.ExpiringUTXOResult{{
			TxID: id, Vout: math.MaxUint32, ExpiryHeight: 44, CreateHeight: 1,
			BlocksToExpiry: -2, AmountSat: 1,
		}},
		StartHeight: start, EndHeight: end, TotalResults: 1,
	}
	empty := btcjson.ListExpiringResult{StartHeight: start, EndHeight: end, ExpiringUTXOs: []btcjson.ExpiringUTXOResult{}, NextHeight: &start, NextOutpoint: &cursor}
	stats := btcjson.ExpiryIndexStatsResult{Disabled: true}
	plan := btcjson.GetReapPlanResult{Height: 145, Enabled: true, Active: true, Picked: 1, TaxTotal: 1,
		RefundTotal: 2, EstWeight: 500, MarkerHash: id}
	commitment := btcjson.GetExpiryCommitmentResult{Enabled: true, TipHeight: 144, TipHash: id, Root: id,
		EnableAtHeight: 145, ActiveAtNextHeight: true}
	client := scriptedRPC(t,
		rpcStep{"listexpiring", "[]", replyJSON(t, page)},
		rpcStep{"listexpiring", `[null,null,null,null,9007199254740993]`, replyJSON(t, empty)},
		rpcStep{"listexpiring", fmt.Sprintf(`[12,144,20,%q]`, cursor), replyJSON(t, page)},
		rpcStep{"getexpiryindexstats", "[]", replyJSON(t, stats)},
		rpcStep{"getreapplan", "[]", replyJSON(t, plan)},
		rpcStep{"getexpirycommitment", "[]", replyJSON(t, commitment)},
	)
	got, err := client.ListExpiring(nil, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, &page, got)
	got, err = client.ListExpiring(nil, nil, nil, nil, &minAmount)
	require.NoError(t, err)
	require.Equal(t, &empty, got)
	got, err = client.ListExpiring(&start, &end, &maxItems, &cursor)
	require.NoError(t, err)
	require.Equal(t, &page, got)
	index, err := client.GetExpiryIndexStats()
	require.NoError(t, err)
	require.Equal(t, &stats, index)
	next, err := client.GetReapPlan()
	require.NoError(t, err)
	require.Equal(t, &plan, next)
	tip, err := client.GetExpiryCommitment()
	require.NoError(t, err)
	require.Equal(t, &commitment, tip)
}

func TestExpiryIndexStatsReplies(t *testing.T) {
	for _, tip := range []int32{-1, 0, math.MaxInt32} {
		want := btcjson.ExpiryIndexStatsResult{TipHeight: tip}
		got, err := FutureGetExpiryIndexStatsResult(snapshotResult(replyJSON(t, want))).Receive()
		require.NoError(t, err)
		require.Equal(t, &want, got)
	}
	for _, keys := range []int{1, 3} {
		want := btcjson.ExpiryIndexStatsResult{TipHeight: 8, TotalUTXOs: 3, TotalExpiryKeys: keys}
		got, err := FutureGetExpiryIndexStatsResult(snapshotResult(replyJSON(t, want))).Receive()
		require.NoError(t, err)
		require.Equal(t, &want, got)
	}
	for _, data := range []string{"null", "{}", `{"disabled":false,"tip_height":null,"total_utxos":1,"total_expiry_keys":1}`,
		`{"disabled":false,"tip_height":8,"total_utxos":3,"total_expiry_keys":0}`,
		`{"disabled":false,"tip_height":8,"total_utxos":0,"total_expiry_keys":1}`,
		`{"disabled":false,"tip_height":8,"total_utxos":3,"total_expiry_keys":4}`,
		`{"tip_height":0,"total_utxos":0,"total_expiry_keys":0}`,
		`{"disabled":false,"tip_height":2,"total_expiry_keys":0}`,
		`{"disabled":false,"tip_height":2,"total_utxos":1}`,
		`{"disabled":false,"tip_height":-2,"total_utxos":0,"total_expiry_keys":0}`,
		`{"disabled":false,"tip_height":-1,"total_utxos":3,"total_expiry_keys":1}`,
		`{"disabled":true,"tip_height":0,"total_utxos":3,"total_expiry_keys":1}`,
		`{"disabled":false,"tip_height":0,"total_utxos":-1,"total_expiry_keys":0}`,
		`{"disabled":false,"tip_height":0,"total_utxos":0,"total_expiry_keys":-1}`,
		`{"disabled":false,"tip_height":"unknown","total_utxos":0,"total_expiry_keys":0}`,
	} {
		got, err := FutureGetExpiryIndexStatsResult(snapshotResult(data)).Receive()
		require.Error(t, err, data)
		require.Nil(t, got)
	}
	offline := btcjson.NewRPCError(-1, "offline")
	got, err := FutureGetExpiryIndexStatsResult(NewFutureError(offline)).Receive()
	require.ErrorIs(t, err, offline)
	require.Nil(t, got)
}

func TestExpiryReapPreview(t *testing.T) {
	for _, want := range []btcjson.GetReapPlanResult{
		{Height: 1, Reason: "disabled"},
		{Height: 99, Enabled: true, Reason: "not yet active"},
		{Height: 100, Enabled: true, Active: true},
	} {
		got, err := FutureGetReapPlanResult(snapshotResult(replyJSON(t, want))).Receive()
		require.NoError(t, err)
		require.Equal(t, &want, got)
	}
	for _, data := range []string{"null", "{}", `{"height":0,"enabled":false}`,
		replyJSON(t, btcjson.GetReapPlanResult{Height: -1}),
		replyJSON(t, btcjson.GetReapPlanResult{Active: true}),
		replyJSON(t, btcjson.GetReapPlanResult{Picked: -1}),
		replyJSON(t, btcjson.GetReapPlanResult{TaxTotal: -1}),
		replyJSON(t, btcjson.GetReapPlanResult{RefundTotal: -1}),
		replyJSON(t, btcjson.GetReapPlanResult{EstWeight: -1}),
		replyJSON(t, btcjson.GetReapPlanResult{Enabled: true, Active: true, Picked: 1, MarkerHash: "00"}),
		replyJSON(t, btcjson.GetReapPlanResult{Enabled: true, Active: true, Picked: 1}),
	} {
		got, err := FutureGetReapPlanResult(snapshotResult(data)).Receive()
		require.Error(t, err, data)
		require.Nil(t, got)
	}
}

func TestExpiryCommitmentReplies(t *testing.T) {
	id := strings.Repeat("AB", 32)
	for _, want := range []btcjson.GetExpiryCommitmentResult{
		{},
		{Enabled: true, Root: id, TipHash: id, TipHeight: 0, EnableAtHeight: 1, ActiveAtNextHeight: true},
		{Enabled: true, Root: id, TipHash: id, TipHeight: math.MaxInt32, Active: true, ActiveAtNextHeight: true},
	} {
		got, err := FutureGetExpiryCommitmentResult(snapshotResult(replyJSON(t, want))).Receive()
		require.NoError(t, err)
		require.Equal(t, &want, got)
	}
	for _, data := range []string{"null", "{}", `{"enabled":true}`,
		replyJSON(t, btcjson.GetExpiryCommitmentResult{Enabled: true, Root: "ab", TipHash: id}),
		replyJSON(t, btcjson.GetExpiryCommitmentResult{Enabled: true, Root: id, TipHash: strings.Repeat("z", 64)}),
		replyJSON(t, btcjson.GetExpiryCommitmentResult{Enabled: true, Root: id, TipHash: id, TipHeight: -2}),
		replyJSON(t, btcjson.GetExpiryCommitmentResult{Active: true}),
	} {
		got, err := FutureGetExpiryCommitmentResult(snapshotResult(data)).Receive()
		require.Error(t, err, data)
		require.Nil(t, got)
	}
}

func TestExpiringPageIntegrity(t *testing.T) {
	id := strings.Repeat("cd", 32)
	row := fmt.Sprintf(`{"txid":%q,"vout":0,"expiry_height":0,"create_height":0,"blocks_to_expiry":0,"amount_sat":0}`, id)
	page := fmt.Sprintf(`{"expiring_utxos":[%s],"start_height":0,"end_height":2,"total_results":1}`, row)
	result, err := FutureListExpiringResult(snapshotResult(page)).Receive()
	require.NoError(t, err)
	require.Equal(t, []btcjson.ExpiringUTXOResult{{TxID: id}}, result.ExpiringUTXOs)
	withCursor := func(suffix string) string { return page[:len(page)-1] + "," + suffix + "}" }
	for _, data := range []string{"null", "{}", `{"expiring_utxos":null,"start_height":0,"end_height":0,"total_results":0}`,
		strings.Replace(page, `"total_results":1`, `"total_results":0`, 1),
		strings.Replace(page, `"start_height":0`, `"start_height":null`, 1),
		strings.Replace(page, `"end_height":2`, `"end_height":-1`, 1),
		strings.Replace(page, `"expiry_height":0`, `"expiry_height":3`, 1),
		strings.Replace(page, `"create_height":0`, `"create_height":1`, 1),
		strings.Replace(page, `"vout":0`, `"vout":null`, 1),
		strings.Replace(page, `"blocks_to_expiry":0,`, "", 1),
		strings.Replace(page, `"amount_sat":0`, `"amount_sat":-1`, 1),
		strings.Replace(page, id, "0", 1),
		strings.Replace(page, row, "null", 1),
		withCursor(`"tip_hash":"bad"`),
		withCursor(`"tip_hash":""`),
		withCursor(`"next_height":0`),
		withCursor(`"next_outpoint":"tx:0"`),
		withCursor(`"next_height":1,"next_outpoint":"bad"`),
		withCursor(`"next_height":1,"next_outpoint":"bad:0"`),
		withCursor(fmt.Sprintf(`"next_height":3,"next_outpoint":"%s:1"`, id)),
		withCursor(fmt.Sprintf(`"next_height":1,"next_outpoint":"%s:4294967296"`, id)),
	} {
		got, err := FutureListExpiringResult(snapshotResult(data)).Receive()
		require.Error(t, err, data)
		require.Nil(t, got)
	}
}

func TestExpiringPageHeight(t *testing.T) {
	id := strings.Repeat("01", 32)
	for _, tc := range []struct {
		name      string
		offset    int64
		created   uint64
		mixed     bool
		wantError bool
	}{
		{"genesis", 7, 0, false, false},
		{"created at tip", 5, 2, false, false},
		{"expired", -1, 3, false, false},
		{"maximum height", 7 - math.MaxInt32, 0, false, false},
		{"before genesis", 8, 0, false, true},
		{"beyond last height", 6 - math.MaxInt32, 0, false, true},
		{"offset underflow", math.MinInt64, 0, false, true},
		{"offset overflow", math.MaxInt64, 0, false, true},
		{"created in future", 5, 3, false, true},
		{"different rows", 5, 1, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := []btcjson.ExpiringUTXOResult{
				{TxID: id, ExpiryHeight: 7, CreateHeight: tc.created, BlocksToExpiry: tc.offset},
			}
			if !tc.wantError || tc.mixed {
				row := rows[0]
				row.Vout++
				row.ExpiryHeight++
				if !tc.mixed {
					row.BlocksToExpiry++
				}
				rows = append(rows, row)
			}
			page := btcjson.ListExpiringResult{StartHeight: 7, EndHeight: 8,
				ExpiringUTXOs: rows, TotalResults: len(rows)}
			got, err := FutureListExpiringResult(snapshotResult(replyJSON(t, page))).Receive()
			if tc.wantError {
				require.Error(t, err)
				require.Nil(t, got)
			} else {
				require.NoError(t, err)
				require.Equal(t, &page, got)
			}
		})
	}
}

func TestExpiringRequestBounds(t *testing.T) {
	id := strings.Repeat("12", 32)
	page := btcjson.ListExpiringResult{
		StartHeight: 5, EndHeight: 8, TotalResults: 2,
		ExpiringUTXOs: []btcjson.ExpiringUTXOResult{
			{TxID: id, Vout: 0, ExpiryHeight: 6, AmountSat: 10},
			{TxID: id, Vout: 1, ExpiryHeight: 6, AmountSat: 11},
		},
	}
	raw := replyJSON(t, page)
	c := newPostClient(t, true, func(req *http.Request) (*http.Response, error) {
		var replies []string
		for i := 5; i > 0; i-- {
			replies = append(replies, fmt.Sprintf(`{"id":%d,"result":%s}`, i, raw))
		}
		return postResponse("[" + strings.Join(replies, ",") + "]"), nil
	})
	start, end, limit, minimum := int32(5), int32(8), 2, int64(10)
	good := c.ListExpiringAsync(&start, &end, &limit, nil, &minimum)
	start, end, limit, minimum = 4, 9, 1, 11
	wrongStart := c.ListExpiringAsync(&start, nil, nil, nil)
	wrongEnd := c.ListExpiringAsync(nil, &end, nil, nil)
	tooMany := c.ListExpiringAsync(nil, nil, &limit, nil)
	tooSmall := c.ListExpiringAsync(nil, nil, nil, nil, &minimum)
	start, end, limit, minimum = 5, 8, 2, 10
	require.NoError(t, c.Send())
	for _, tc := range []struct {
		future FutureListExpiringResult
		want   string
	}{
		{wrongStart, "height range"}, {wrongEnd, "height range"},
		{tooMany, "limit"}, {tooSmall, "minimum"},
	} {
		got, err := tc.future.Receive()
		require.ErrorContains(t, err, tc.want)
		require.Nil(t, got)
	}
	got, err := good.Receive()
	require.NoError(t, err)
	require.Equal(t, &page, got)
}

func TestExpiringRowOrder(t *testing.T) {
	id := strings.Repeat("ab", 32)
	lower, higher := "9"+id[1:], "c"+id[1:]
	for _, tc := range []struct {
		name, txid string
		vout       uint32
		height     uint64
		amount     int64
		valid      bool
	}{
		{"duplicate", strings.ToUpper(id), 9, 4, 1, false},
		{"same output at two heights", strings.ToUpper(id), 9, 5, 1, false},
		{"different output at two heights", id, 10, 5, 1, true},
		{"earlier output", id, 8, 4, 1, false},
		{"earlier transaction", lower, math.MaxUint32, 4, 1, false},
		{"earlier height", higher, 0, 3, 1, false},
		{"amount outside supply", id, 10, 4, btcutil.MaxSatoshi + 1, false},
		{"numeric output", strings.ToUpper(id), 10, 4, btcutil.MaxSatoshi, true},
		{"later transaction", strings.ToUpper(higher), 0, 4, 0, true},
		{"next height", lower, 0, 5, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := btcjson.ListExpiringResult{
				StartHeight: 3, EndHeight: 5, TotalResults: 2,
				ExpiringUTXOs: []btcjson.ExpiringUTXOResult{
					{TxID: id, Vout: 9, ExpiryHeight: 4, BlocksToExpiry: 1},
					{TxID: tc.txid, Vout: tc.vout, ExpiryHeight: tc.height,
						BlocksToExpiry: int64(tc.height) - 3, AmountSat: tc.amount},
				},
			}
			got, err := FutureListExpiringResult(snapshotResult(replyJSON(t, page))).Receive()
			if !tc.valid {
				require.Error(t, err)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, &page, got)
		})
	}
}

func TestExpiringCursorProgress(t *testing.T) {
	id := strings.Repeat("0", 63) + "a"
	for _, tc := range []struct {
		name       string
		row        int
		next       string
		nextHeight int32
		limit      int
		minimum    int64
		valid      bool
	}{
		{"repeat start", 9, "", 0, 2, 0, false},
		{"backwards", 8, "", 0, 2, 1, false},
		{"cursor before row", 11, id + ":10", 2, 2, 1, false},
		{"cursor skips output", 10, id + ":11", 2, 2, 0, false},
		{"full filtered page", 10, id + ":11", 2, 1, 1, false},
		{"empty unfiltered", -1, id + ":10", 2, 2, 0, false},
		{"empty stationary", -1, id + ":9", 2, 2, 1, false},
		{"empty earlier", -1, id + ":8", 2, 2, 1, false},
		{"numeric advance", 10, strings.ToUpper(id) + ":10", 2, 1, 0, true},
		{"hidden tail", 10, id + ":11", 2, 2, 1, true},
		{"empty advance", -1, id + ":10", 2, 2, 1, true},
		{"new height", -1, id + ":0", 3, 2, 1, true},
		{"empty terminal", -1, "", 0, 2, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := btcjson.ListExpiringResult{StartHeight: 2, EndHeight: 3,
				ExpiringUTXOs: []btcjson.ExpiringUTXOResult{}}
			if tc.row >= 0 {
				page.ExpiringUTXOs = append(page.ExpiringUTXOs, btcjson.ExpiringUTXOResult{
					TxID: id, Vout: uint32(tc.row), ExpiryHeight: 2, AmountSat: 1,
				})
				page.TotalResults = 1
			}
			if tc.next != "" {
				page.NextHeight, page.NextOutpoint = &tc.nextHeight, &tc.next
			}
			after := "A:9"
			params := fmt.Sprintf(`[2,3,%d,"A:9",%d]`, tc.limit, tc.minimum)
			client := scriptedRPC(t, rpcStep{"listexpiring", params, replyJSON(t, page)})
			f := client.ListExpiringAsync(&page.StartHeight, &page.EndHeight, &tc.limit, &after, &tc.minimum)
			after = "A:11"
			got, err := f.Receive()
			if !tc.valid {
				require.Error(t, err)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, &page, got)
		})
	}
}

func TestExpiryIndexStatsBlockIdentity(t *testing.T) {
	id := strings.Repeat("3a", 32)
	for _, tc := range []struct {
		name            string
		hash            string
		height          int32
		disabled, valid bool
	}{
		{"genesis", id, 0, false, true},
		{"uppercase", strings.ToUpper(id), 124, false, true},
		{"empty", "", 5, false, false},
		{"abbreviated", id[:62], 5, false, false},
		{"oversized", "00" + id, 5, false, false},
		{"nonhex", "xx" + id[2:], 5, false, false},
		{"zero", strings.Repeat("0", 64), 5, false, false},
		{"unpublished", id, -1, false, false},
		{"disabled", id, 0, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fmt.Sprintf(`{"disabled":%t,"tip_height":%d,"tip_hash":%q,"total_utxos":0,"total_expiry_keys":0}`, tc.disabled, tc.height, tc.hash)
			result, err := FutureGetExpiryIndexStatsResult(snapshotResult(data)).Receive()
			if !tc.valid {
				require.Error(t, err)
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			require.Equal(t, id, result.TipHash)
			require.Equal(t, tc.height, result.TipHeight)
		})
	}
}

func TestCommitmentTipAndActivation(t *testing.T) {
	id := strings.Repeat("ab", 32)
	empty := strings.Repeat("0", 64)
	for _, tc := range []struct {
		name                string
		height, activation  int32
		hash                string
		active, next, valid bool
	}{
		{"unpublished", -1, 100, empty, false, false, true},
		{"unpublished with block", -1, 100, id, false, false, false},
		{"genesis without block", 0, 100, empty, false, false, false},
		{"unknown activation", 0, 0, id, false, false, true},
		{"negative activation", 50, -1, id, true, true, false},
		{"before", 98, 100, id, false, false, true},
		{"next too early", 98, 100, id, false, true, false},
		{"active next", 99, 100, id, false, true, true},
		{"missing next", 99, 100, id, false, false, false},
		{"active too soon", 99, 100, id, true, true, false},
		{"at activation", 100, 100, id, true, true, true},
		{"active too late", 100, 100, id, false, true, false},
		{"inactive next", 100, 100, id, true, false, false},
		{"last height", math.MaxInt32, math.MaxInt32, id, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := &btcjson.GetExpiryCommitmentResult{
				Enabled: true, TipHeight: tc.height, TipHash: tc.hash, Root: id,
				EnableAtHeight: tc.activation, Active: tc.active, ActiveAtNextHeight: tc.next,
			}
			got, err := FutureGetExpiryCommitmentResult(snapshotResult(replyJSON(t, want))).Receive()
			if !tc.valid {
				require.Error(t, err)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

func TestReapSummaryConsistency(t *testing.T) {
	id := strings.Repeat("a1", 32)
	for _, tc := range []struct {
		name                string
		picked              int
		weight, tax, refund int64
		marker              string
		valid               bool
	}{
		{"empty", 0, 0, 0, 0, "", true},
		{"empty with tax", 0, 0, 1, 0, "", false},
		{"empty with refund", 0, 0, 0, 1, "", false},
		{"empty with weight", 0, 400, 0, 0, "", false},
		{"empty with marker", 0, 0, 0, 0, id, false},
		{"zero value output", 1, 400, 0, 0, id, true},
		{"missing weight", 1, 0, 1, 1, id, false},
		{"total supply", 1, 400, 1, btcutil.MaxSatoshi - 1, id, true},
		{"over supply", 1, 400, 1, btcutil.MaxSatoshi, id, false},
		{"sum out of range", 2, 900, math.MaxInt64, math.MaxInt64, id, false},
		{"invalid marker encoding", 1, 400, 1, 1, strings.Repeat("P", 64), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := &btcjson.GetReapPlanResult{
				Enabled: true, Height: 145, Active: true, Picked: tc.picked,
				TaxTotal: tc.tax, RefundTotal: tc.refund, EstWeight: tc.weight, MarkerHash: tc.marker,
			}
			got, err := FutureGetReapPlanResult(snapshotResult(replyJSON(t, want))).Receive()
			if !tc.valid {
				require.Error(t, err)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

func TestReapPlanParent(t *testing.T) {
	id := strings.Repeat("AB", 32)
	for _, tc := range []struct {
		name    string
		enabled bool
		height  int32
		parent  string
		valid   bool
	}{
		{"older node", true, 1, "", true},
		{"before activation", true, 1, id, true},
		{"disabled", false, 1, id, false},
		{"no parent at genesis", true, 0, id, false},
		{"zero", true, 1, strings.Repeat("0", 64), false},
		{"short", true, 1, "ab", false},
		{"nonhex", true, 1, strings.Repeat("z", 64), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := btcjson.GetReapPlanResult{Enabled: tc.enabled, Height: tc.height, ParentHash: tc.parent}
			got, err := FutureGetReapPlanResult(snapshotResult(replyJSON(t, plan))).Receive()
			if !tc.valid {
				require.Error(t, err)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, strings.ToLower(tc.parent), got.ParentHash)
		})
	}
}

// Older nodes omit these fields. A returned field, including on an
// empty page, must identify a real block before tools can use it.
func TestExpiryOptionalBlockHashes(t *testing.T) {
	for _, tc := range []struct {
		name, field, body string
		read              func(string) (any, error)
	}{
		{"page", "tip_hash", `"start_height":1,"end_height":2,"total_results":0,"expiring_utxos":[]`,
			func(data string) (any, error) {
				return FutureListExpiringResult(snapshotResult(data)).Receive()
			}},
		{"statistics", "tip_hash", `"disabled":false,"tip_height":1,"total_utxos":0,"total_expiry_keys":0`,
			func(data string) (any, error) {
				return FutureGetExpiryIndexStatsResult(snapshotResult(data)).Receive()
			}},
		{"plan", "parent_hash", `"enabled":true,"height":2,"active":false,"picked":0,"tax_total":0,"refund_total":0,"est_weight":0`,
			func(data string) (any, error) {
				return FutureGetReapPlanResult(snapshotResult(data)).Receive()
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old, err := tc.read("{" + tc.body + "}")
			require.NoError(t, err)
			require.NotNil(t, old)
			for _, value := range []string{"null", `""`, "0", `"` + strings.Repeat("0", 64) + `"`} {
				result, err := tc.read(fmt.Sprintf(`{%s,%q:%s}`, tc.body, tc.field, value))
				require.Error(t, err, value)
				require.Nil(t, result)
			}
		})
	}
}
