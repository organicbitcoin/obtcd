// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package fullblocktests

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// TestGeneratedScenario checks the metadata consumed by the full-block
// tests independently of the chain implementation that processes them.
func TestGeneratedScenario(t *testing.T) {
	tests, err := Generate(false)
	require.NoError(t, err)
	require.NotEmpty(t, tests)
	require.Len(t, tests[0], int(regressionNetParams.CoinbaseMaturity))

	accepted := make(map[string]AcceptedBlock)
	heights := map[chainhash.Hash]int32{regressionNetParams.GenesisBlock.BlockHash(): 0}
	rejected := make(map[string]RejectedBlock)
	var disconnects []BlockDisconnectExpectUTXO
	var orphaned []string
	var nonCanonical []byte
	for _, group := range tests {
		require.NotEmpty(t, group)
		for _, test := range group {
			switch item := test.(type) {
			case AcceptedBlock:
				block := item.Block
				require.NotNil(t, block)
				if !item.IsOrphan {
					h, ok := heights[block.Header.PrevBlock]
					require.True(t, ok, item.Name)
					require.Equal(t, h+1, item.Height, item.Name)
				} else {
					require.False(t, item.IsMainChain)
					orphaned = append(orphaned, item.Name)
				}
				root := blockchain.CalcMerkleRoot(btcutil.NewBlock(block).Transactions(), false)
				require.Equal(t, root, block.Header.MerkleRoot, item.Name)
				_, exists := accepted[item.Name]
				require.False(t, exists, item.Name)
				accepted[item.Name] = item
				heights[block.BlockHash()] = item.Height
			case ExpectedTip:
				tip, ok := accepted[item.Name]
				require.True(t, ok, item.Name)
				require.Equal(t, tip.Height, item.Height)
				require.Equal(t, tip.Block.BlockHash(), item.Block.BlockHash())
			case RejectedBlock:
				rejected[item.Name] = item
			case RejectedNonCanonicalBlock:
				nonCanonical = item.RawBlock
				var block wire.MsgBlock
				var msgErr *wire.MessageError
				require.ErrorAs(t, block.BtcDecode(bytes.NewReader(nonCanonical), 0, wire.BaseEncoding), &msgErr)
			case OrphanOrRejectedBlock:
				require.NotNil(t, item.Block)
				require.Positive(t, item.Height)
			case BlockDisconnectExpectUTXO:
				disconnects = append(disconnects, item)
			default:
				t.Fatalf("unhandled scenario %T", item)
			}
		}
	}

	for i, test := range tests[0] {
		item := test.(AcceptedBlock)
		require.Equal(t, fmt.Sprintf("bm%d", i), item.Name)
		require.Equal(t, int32(i+1), item.Height)
		require.True(t, item.IsMainChain)
	}
	require.Equal(t, []string{"b13", "b14"}, orphaned)
	require.Equal(t, blockchain.ErrBadCoinbaseValue, rejected["b12"].RejectCode)
	require.Equal(t, blockchain.ErrHighHash, rejected["b46"].RejectCode)
	// Invalid and valid twins deliberately have the same header.
	invalid, valid := rejected["b56"].Block, accepted["b57"].Block
	require.Equal(t, blockchain.ErrDuplicateTx, rejected["b56"].RejectCode)
	require.Equal(t, invalid.BlockHash(), valid.BlockHash())
	require.Len(t, invalid.Transactions, 4)
	require.Len(t, valid.Transactions, 3)
	require.Greater(t, len(nonCanonical), 80)
	require.Equal(t, chainhash.DoubleHashH(nonCanonical[:80]), accepted["b64"].Block.BlockHash())

	require.Len(t, disconnects, 3)
	for i, want := range []bool{true, false, true} {
		require.Equal(t, want, disconnects[i].Expected)
	}
	require.Equal(t, accepted["b83a"].Block.BlockHash(), disconnects[0].BlockHash)
	require.Equal(t, accepted["b82a"].Block.BlockHash(), disconnects[1].BlockHash)
	require.Equal(t, disconnects[1].BlockHash, disconnects[2].BlockHash)
	require.Equal(t, disconnects[0].OutPoint, disconnects[1].OutPoint)
	require.Equal(t, accepted["b82a"].Block.Transactions[1].TxHash(), disconnects[0].OutPoint.Hash)
	require.Equal(t, accepted["b82a"].Block.Transactions[1].TxIn[0].PreviousOutPoint, disconnects[2].OutPoint)
	require.Equal(t, "b84", tests[len(tests)-1][0].(AcceptedBlock).Name)

	// The four additional outputs must be independently mutable.
	outs := accepted["b75"].Block.Transactions[1].TxOut
	outs[2].PkScript[0] = txscript.OP_FALSE
	for _, out := range outs[3:6] {
		require.Equal(t, []byte{txscript.OP_TRUE}, out.PkScript)
	}
	require.Equal(t, []byte{txscript.OP_TRUE}, accepted["bm0"].Block.Transactions[0].TxOut[0].PkScript)
}

func TestGeneratedGenesis(t *testing.T) {
	// The generator intentionally owns an independent regtest fixture.
	// Its transaction must commit to the header and the header to the
	// declared hash. Compare serialized bytes with the node separately.
	params := regressionNetParams
	genesis := params.GenesisBlock
	t.Run("header", func(t *testing.T) {
		require.Equal(t, *params.GenesisHash, genesis.BlockHash())
		require.Equal(t, *chaincfg.RegressionNetParams.GenesisHash, *params.GenesisHash)
	})
	t.Run("transaction", func(t *testing.T) {
		require.Len(t, genesis.Transactions, 1)
		require.Equal(t, genesis.Header.MerkleRoot, genesis.Transactions[0].TxHash())
	})
	t.Run("serialized", func(t *testing.T) {
		var got, want bytes.Buffer
		require.NoError(t, genesis.Serialize(&got))
		require.NoError(t, chaincfg.RegressionNetParams.GenesisBlock.Serialize(&want))
		require.Equal(t, want.Bytes(), got.Bytes())
	})
}

// Exercise the same large-reorg construction at a depth that is practical
// under the race detector. Preserve the full-size blocks and both tip flips.
func TestGeneratedReorg(t *testing.T) {
	const depth = 3
	tests, err := generate(depth)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(tests), 6)
	tail := tests[len(tests)-6:]
	base := tail[0][0].(AcceptedBlock)
	require.Equal(t, "b84", base.Name)
	require.Len(t, tail[1], depth)
	require.Len(t, tail[2], depth+1)
	checkChild := func(parent AcceptedBlock, test TestInstance, main bool) AcceptedBlock {
		t.Helper()
		block := test.(AcceptedBlock)
		require.Equal(t, parent.Height+1, block.Height)
		require.Equal(t, parent.Block.BlockHash(), block.Block.Header.PrevBlock)
		require.Equal(t, main, block.IsMainChain)
		require.False(t, block.IsOrphan)
		return block
	}
	checkTip := func(block AcceptedBlock, test TestInstance) {
		t.Helper()
		tip := test.(ExpectedTip)
		require.Equal(t, block.Name, tip.Name)
		require.Equal(t, block.Height, tip.Height)
		require.Equal(t, block.Block.BlockHash(), tip.Block.BlockHash())
	}
	first, second := base, base
	for i := 0; i < depth; i++ {
		first = checkChild(first, tail[1][i], true)
		require.Equal(t, maxBlockSize, first.Block.SerializeSize())
		second = checkChild(second, tail[2][i], false)
		require.NotEqual(t, first.Block.BlockHash(), second.Block.BlockHash())
	}
	checkTip(first, tail[2][depth])
	second = checkChild(second, tail[3][0], true)
	first = checkChild(first, tail[4][0], false)
	checkTip(second, tail[4][1])
	first = checkChild(first, tail[5][0], true)
	require.Equal(t, second.Height+1, first.Height)
}
