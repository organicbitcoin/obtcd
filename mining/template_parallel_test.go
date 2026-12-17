// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package mining

import (
	"sync"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestParallelTemplatesSharedTransactions(t *testing.T) {
	h := setupBoundaryHarnessAtHeight(t, 220, []int32{100})
	defer h.cleanup()
	g := h.generator
	g.reapIndex = nil
	const fee = 10_000
	parent := buildSpendTxWithOutputScript(h.spendable[100], h.values[100], fee, buildP2WSHOpTrueScript(t))
	child := buildP2WSHOpTrueWitnessSpend(wire.OutPoint{Hash: *parent.Hash()}, h.values[100]-fee, fee)
	g.txSource = newStaticTxSource([]*TxDesc{
		makeTxDesc(parent, fee, fee), makeTxDesc(child, fee, fee),
	})
	address, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), h.params)
	require.NoError(t, err)

	// Both payout modes see the same transaction descriptors, as do
	// concurrent callers of the generator outside the RPC server.
	const workers = 8
	var blocks [workers]*BlockTemplate
	var errs [workers]error
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			var payout btcutil.Address
			if i%2 == 1 {
				payout = address
			}
			blocks[i], errs[i] = g.NewBlockTemplate(payout)
		}()
	}
	close(start)
	wg.Wait()
	for i, tmpl := range blocks {
		require.NoError(t, errs[i])
		require.Equal(t, i%2 == 1, tmpl.ValidPayAddress)
		require.True(t, templateContainsTx(tmpl, parent.Hash()))
		require.True(t, templateContainsTx(tmpl, child.Hash()))
		require.NotEmpty(t, tmpl.WitnessCommitment)
		require.NoError(t, blockchain.ValidateWitnessCommitment(btcutil.NewBlock(tmpl.Block)))
	}
}
