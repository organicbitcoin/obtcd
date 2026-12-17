// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package mining

import (
	"sync"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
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
	parentID := parent.MsgTx().TxHash()
	childWitnessID := child.MsgTx().WitnessHash()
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

	// Each worker can now roll its own coinbase while the other templates
	// and the transaction source remain in use. Recompute the merkle roots
	// after all workers finish so accidental sharing is visible.
	for i, tmpl := range blocks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = g.UpdateExtraNonce(tmpl.Block, tmpl.Height, uint64(i+1))
		}()
	}
	wg.Wait()
	seen := make(map[chainhash.Hash]bool)
	for i, tmpl := range blocks {
		require.NoError(t, errs[i])
		block := btcutil.NewBlock(tmpl.Block)
		root := blockchain.CalcMerkleRoot(block.Transactions(), false)
		require.Equal(t, root, tmpl.Block.Header.MerkleRoot)
		require.False(t, seen[root], "worker %d shares a coinbase", i)
		seen[root] = true
		require.Len(t, tmpl.Block.Transactions, 3)
		require.Equal(t, parentID, tmpl.Block.Transactions[1].TxHash())
		require.Equal(t, childWitnessID, tmpl.Block.Transactions[2].WitnessHash())
		require.NoError(t, blockchain.ValidateWitnessCommitment(block))
	}
}
