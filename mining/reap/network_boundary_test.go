// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package reap

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Use synthetic entries only. Exercise the selector, serialized transaction
// and node input checks with the unmodified parameters for each network.
func TestCanonicalPrefixNetworkCaps(t *testing.T) {
	for _, net := range []struct {
		params       *chaincfg.Params
		normal, dust int
	}{
		{&chaincfg.ObtcMainNetParams, 256, 1024},
		{&chaincfg.ObtcMainNet72hParams, 256, 1024},
		{&chaincfg.ObtcTestNetParams, 500, 1000},
		{&chaincfg.ObtcRegTestParams, 200, 400},
	} {
		t.Run(net.params.Name, func(t *testing.T) {
			p := DefaultREAPParamsForNet(net.params, SortModeStrict)
			ep := chaincfg.GetExpiryParams(net.params)
			require.Equal(t, net.normal, p.MaxInputs)
			require.Equal(t, net.dust, p.DustMaxInputs)
			require.EqualValues(t, 400000, p.WeightBudget)
			require.EqualValues(t, 720, p.DustThresholdSat)
			h := max(ep.ReapConsensusAtHeight, int32(ep.WindowBlocks)+10)
			type group struct {
				count  int
				amount int64
			}
			check := func(name string, want int, reject string, groups ...group) {
				t.Helper()
				t.Run(name, func(t *testing.T) {
					view := blockchain.NewUtxoViewpoint()
					var candidates []blockchain.ReapPrefixCandidate
					var inputs []wire.OutPoint
					for i, g := range groups {
						origin := int32(i + 1)
						for j := 0; j < g.count; j++ {
							// Tie on expiry, amount and hash, crossing vout 255.
							// Then advance the raw txid while resetting vout.
							op := wire.OutPoint{Index: uint32(j % 257)}
							op.Hash[0] = byte(i + 1)
							binary.BigEndian.PutUint32(op.Hash[1:], uint32(j/257+1))
							view.Entries()[op] = blockchain.NewUtxoEntry(
								wire.NewTxOut(g.amount, []byte{0x51}), origin, false)
							row := blockchain.ReapPrefixCandidate{OutPoint: op,
								ExpiryKey: ep.CalculateExpiryKey(origin), Amount: g.amount}
							if len(candidates) > 0 {
								require.Negative(t, blockchain.CompareReapCandidates(candidates[len(candidates)-1], row))
							}
							candidates = append(candidates, row)
							inputs = append(inputs, op)
						}
					}
					plan, err := SelectPrefixCandidates(context.Background(), h, candidates, p)
					require.NoError(t, err)
					require.Equal(t, inputs[:want], plan.Inputs)
					require.Equal(t, want, plan.Stats.Picked)
					require.Equal(t, len(inputs)-want, plan.Stats.Skipped)
					tx, trimmed, weight, err := BuildBudgetedBlueprint(plan, view, p, 0)
					require.NoError(t, err)
					require.NotNil(t, tx)
					require.Equal(t, plan.Inputs, trimmed.Inputs)
					require.Equal(t, blockchain.GetTransactionWeight(tx), weight)
					require.LessOrEqual(t, weight, p.WeightBudget)
					fee, err := blockchain.CheckTransactionInputs(tx, h, view, net.params)
					require.NoError(t, err)
					require.Equal(t, plan.TaxTotal, fee)
					if reject == "" {
						require.Len(t, inputs, want)
						return
					}
					// Rebuild the marker and refunds for the longer list so
					// only the input cap or a trailing tier can reject it.
					all, err := normalizePlan(REAPPlan{Height: h, Inputs: inputs}, view, p)
					require.NoError(t, err)
					msg, err := BuildBlueprint(all, view, p)
					require.NoError(t, err)
					_, err = blockchain.CheckTransactionInputs(btcutil.NewTx(msg), h, view, net.params)
					var rule blockchain.RuleError
					require.ErrorAs(t, err, &rule)
					require.Equal(t, blockchain.ErrBadTxInput, rule.ErrorCode)
					require.ErrorContains(t, err, reject)
				})
			}
			n, d := net.normal, net.dust
			for _, delta := range []int{-1, 0, 1} {
				normalErr, dustErr := "", ""
				if delta == 1 {
					normalErr, dustErr = "normal input count", "dust input count"
				}
				check(fmt.Sprintf("normal%+d", delta), min(n, n+delta), normalErr, group{n + delta, 720})
				check(fmt.Sprintf("dust%+d", delta), min(d, d+delta), dustErr, group{d + delta, 719})
			}
			check("normal last", d-1+n, "", group{d - 1, 719}, group{n, 720})
			check("dust last", n-1+d, "", group{n - 1, 721}, group{d, 1})
			check("after dust cap", d, "after a tier cap", group{d, 719}, group{1, 720})
			check("after normal cap", n, "after a tier cap", group{n, 720}, group{1, 719})
			check("zero uses normal tier", n, "normal input count", group{1, 0}, group{n, 720})
		})
	}
}
