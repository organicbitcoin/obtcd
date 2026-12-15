// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package reap

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/stretchr/testify/require"
)

func budgetFixture(t testing.TB, count, size int, mixed bool) (REAPPlan, *blockchain.UtxoViewpoint) {
	t.Helper()
	plan := REAPPlan{Height: 123456, Stats: REAPStats{Candidates: count + 7}}
	view := blockchain.NewUtxoViewpoint()
	for i := 0; i < count; i++ {
		script := bytes.Repeat([]byte{0x51}, size)
		script[0] = 0x52 + byte(i%13)
		script[1] = 0x52 + byte(i/13%13)
		script[2] = 0x52 + byte(i/169%13)
		amount := int64(10000 + i)
		if mixed {
			switch i % 5 {
			case 0, 1:
				amount = 1
			case 2, 3:
				script = []byte{0x51}
			}
		}
		plan.Inputs = append(plan.Inputs, addUtxoWithScript(t, view, amount, uint32(i), script))
	}
	return plan, view
}

// Compare against independently normalized and serialized prefixes, including
// the decimal marker boundaries and both CompactSize count transitions.
func TestBudgetPrefixMatchesSerialization(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		plan, view := budgetFixture(t, 260, 32, mixed)
		p := DefaultREAPParams(SortModeStrict)
		for _, n := range []int{1, 2, 9, 10, 11, 99, 100, 101, 251, 252, 253, 254, 259, 260} {
			t.Run(fmt.Sprintf("mixed=%t/count=%d", mixed, n), func(t *testing.T) {
				want := plan
				want.Inputs = want.Inputs[:n]
				want, err := normalizePlan(want, view, p)
				require.NoError(t, err)
				msg, err := BuildBlueprint(want, view, p)
				require.NoError(t, err)
				weight := blockchain.GetTransactionWeight(btcutil.NewTx(msg))
				want.Stats.EstWeight = weight
				var encoded bytes.Buffer
				require.NoError(t, msg.Serialize(&encoded))
				for _, budgets := range [][2]int64{{weight, 0}, {0, weight + 1}, {weight, weight + 1}, {weight + 1, weight + 1}} {
					p.WeightBudget = budgets[0]
					tx, got, gotWeight, err := BuildBudgetedBlueprint(plan, view, p, budgets[1])
					require.NoError(t, err)
					require.NotNil(t, tx)
					require.Equal(t, want, got)
					require.Equal(t, weight, gotWeight)
					var actual bytes.Buffer
					require.NoError(t, tx.MsgTx().Serialize(&actual))
					require.Equal(t, encoded.Bytes(), actual.Bytes())
				}
			})
		}
	}
}

func BenchmarkBudgetPrefix(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
		hard int64
	}{
		{"fits", 34, 0}, {"trim", 2048, 0}, {"small-space", 34, 1000},
	} {
		b.Run(tc.name, func(b *testing.B) {
			plan, view := budgetFixture(b, 256, tc.size, false)
			p := DefaultREAPParams(SortModeStrict)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				tx, _, _, err := BuildBudgetedBlueprint(plan, view, p, tc.hard)
				if err != nil || tx == nil {
					b.Fatalf("build: %v", err)
				}
			}
		})
	}
}
