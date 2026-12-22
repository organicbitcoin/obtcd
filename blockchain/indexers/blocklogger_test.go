// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"bytes"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btclog"
	"github.com/stretchr/testify/require"
)

func TestIndexProgressWindow(t *testing.T) {
	var output bytes.Buffer
	logger := btclog.NewBackend(&output).Logger("INDX")
	logger.SetLevel(btclog.LevelInfo)
	progress := newBlockProgressLogger("Indexed", logger)
	first := makeTestBlock(chainhash.Hash{}, 1, 1, makeCoinbaseTx(1, []byte{0x51}, 10))
	second := makeTestBlock(*first.Hash(), 2, 2, makeCoinbaseTx(2, []byte{0x51}, 9), makeSpendTx(*first.Transactions()[0].Hash(), 0, []byte{0x51}, 8))
	report := func(block *btcutil.Block) {
		t.Helper()
		earlier := time.Now().Add(-11 * time.Second)
		progress.lastBlockLogTime = earlier
		progress.LogBlockHeight(block)
		require.True(t, progress.lastBlockLogTime.After(earlier))
		require.Zero(t, progress.receivedLogBlocks)
		require.Zero(t, progress.receivedLogTx)
	}
	progress.LogBlockHeight(first)
	require.Empty(t, output.String())
	report(second)
	require.Contains(t, output.String(), "Indexed 2 blocks in the last ")
	require.Contains(t, output.String(), "(3 transactions, height 2, ")
	require.Contains(t, output.String(), second.MsgBlock().Header.Timestamp.String())
	output.Reset()
	report(first)
	require.Contains(t, output.String(), "Indexed 1 block in the last ")
	require.Contains(t, output.String(), "(1 transaction, height 1, ")
}
