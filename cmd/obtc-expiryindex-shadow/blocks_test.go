// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Use the first blocks from the checked-in historical archive. Each block
// after genesis contributes a single unspent output at a distinct height.
func shadowBlocks(t *testing.T, path string) []*btcutil.Block {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "blockchain", "testdata", "blk_0_to_14131.dat"))
	require.NoError(t, err)
	defer f.Close()
	params := &chaincfg.MainNetParams
	db, err := database.Create("ffldb", path, params.Net)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	chain, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: params, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 1 << 20,
	})
	require.NoError(t, err)
	blocks := make([]*btcutil.Block, 5)
	for height := range blocks {
		var header [2]uint32
		require.NoError(t, binary.Read(f, binary.LittleEndian, &header))
		require.Equal(t, uint32(params.Net), header[0])
		reader := &io.LimitedReader{R: f, N: int64(header[1])}
		blocks[height], err = btcutil.NewBlockFromReader(reader)
		require.NoError(t, err)
		require.Zero(t, reader.N)
		if height == 0 {
			require.Equal(t, params.GenesisHash, blocks[height].Hash())
			continue
		}
		active, orphan, err := chain.ProcessBlock(blocks[height], blockchain.BFNone)
		require.NoError(t, err)
		require.True(t, active)
		require.False(t, orphan)
	}
	require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))
	return blocks
}

func TestShadowHistoricalSource(t *testing.T) {
	root := t.TempDir()
	source, index := filepath.Join(root, "source"), filepath.Join(root, "index")
	blocks := shadowBlocks(t, source)
	params := &chaincfg.ObtcMainNetParams
	expiry := chaincfg.GetExpiryParams(params)
	height := int32(expiry.CalculateExpiryKey(4))
	args := []string{"--source-dbpath=" + source, "--index-dbpath=" + index,
		"--fork-height=2", "--fork-hash=" + blocks[2].Hash().String(),
		"--batch-size=3", "--progress-every=2", "--reap-limit=2", "--list-limit=4",
		fmt.Sprintf("--benchmark-height=%d", height)}
	var out, diagnostics bytes.Buffer
	require.Equal(t, 0, command(args, &out, &diagnostics), diagnostics.String())
	var report result
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	require.Equal(t, blocks[2].Hash().String(), report.ForkHash)
	require.Equal(t, blocks[4].Hash().String(), report.SourceBestHash)
	require.Equal(t, report.SourceBestHash, report.Build.ChainTipHash)
	require.EqualValues(t, 4, report.SourceBestHeight)
	require.EqualValues(t, 4, report.Build.SeenUTXOs)
	require.EqualValues(t, 4, report.Build.IndexedUTXOs)
	require.Equal(t, 4, report.IndexStats.TotalExpiryKeys)
	require.Len(t, report.QueryBenchmarks, 2)
	require.Equal(t, 2, report.QueryBenchmarks[0].Results)
	require.True(t, report.QueryBenchmarks[0].HasMore)
	require.Equal(t, 4, report.QueryBenchmarks[1].Results)
	require.False(t, report.QueryBenchmarks[1].HasMore)

	db, err := database.Open("ffldb", index, wire.MainNet)
	require.NoError(t, err)
	defer db.Close()
	idx, err := expiryindex.NewExpiryIndex(db, params)
	require.NoError(t, err)
	stats, tip, err := idx.GetStatsWithTip()
	require.NoError(t, err)
	require.Equal(t, report.IndexStats, stats)
	require.Equal(t, report.SourceBestHash, tip.String())
	rows, err := idx.ReapPrefixCandidates(height, 10)
	require.NoError(t, err)
	require.Len(t, rows, 4)
	for i, row := range rows {
		coinbase := blocks[i+1].MsgBlock().Transactions[0]
		require.Equal(t, wire.OutPoint{Hash: coinbase.TxHash()}, row.OutPoint)
		require.Equal(t, coinbase.TxOut[0].Value, row.Amount)
		require.Equal(t, expiry.CalculateExpiryKey(int32(i+1)), row.ExpiryKey)
	}
	require.Contains(t, diagnostics.String(), "progress seen=2 indexed=2")
	require.Contains(t, diagnostics.String(), "progress seen=4 indexed=4")
}
