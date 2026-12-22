// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package netsync

import (
	"bytes"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btclog"
	"github.com/stretchr/testify/require"
)

func TestSyncProgressWindow(t *testing.T) {
	chain := createNetsyncTestChain(t, &chaincfg.RegressionNetParams)
	var output bytes.Buffer
	logger := btclog.NewBackend(&output).Logger("SYNC")
	logger.SetLevel(btclog.LevelInfo)
	progress := newBlockProgressLogger("Processed", logger)
	block := btcutil.NewBlock(&wire.MsgBlock{Transactions: []*wire.MsgTx{wire.NewMsgTx(1)}})
	block.SetHeight(22)
	earlier := time.Now().Add(-11 * time.Second)
	progress.SetLastLogTime(earlier)
	progress.LogBlockHeight(block, chain)
	require.Contains(t, output.String(), "Processed 1 block in the last ")
	require.Contains(t, output.String(), "(1 transaction, height 22, ")
	require.Contains(t, output.String(), fmt.Sprintf("~%d MiB cache", chain.CachedStateSize()>>20))
	require.True(t, progress.lastBlockLogTime.After(earlier))
	require.Zero(t, progress.receivedLogBlocks)
	require.Zero(t, progress.receivedLogTx)
	output.Reset()
	progress.LogBlockHeight(block, chain)
	require.Empty(t, output.String())

	// Header synchronization can move the start of the reporting window.
	// Updating that timestamp must be serialized with progress accounting.
	const count = 64
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		for range count {
			progress.SetLastLogTime(time.Now())
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for range count {
			progress.LogBlockHeight(block, chain)
		}
	}()
	close(start)
	wg.Wait()
	require.Empty(t, output.String())
	require.Equal(t, int64(count+1), progress.receivedLogBlocks)
	require.Equal(t, int64(count+1), progress.receivedLogTx)
	block.SetHeight(87)
	progress.SetLastLogTime(earlier)
	progress.LogBlockHeight(block, chain)
	require.Contains(t, output.String(), "Processed 66 blocks in the last ")
	require.Contains(t, output.String(), "(66 transactions, height 87, ")
	require.Zero(t, progress.receivedLogBlocks)
	require.Zero(t, progress.receivedLogTx)
}
