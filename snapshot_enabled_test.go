// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/testsnapshot"
	"github.com/stretchr/testify/require"
)

func snapshotArgs(t *testing.T) []string {
	t.Helper()
	return append(restartMiningArgs(t), "--prune=1536", "--nocfilters", "--expiryindex")
}

func snapshotTree(t *testing.T, path string) map[string][32]byte {
	t.Helper()
	sums := make(map[string][32]byte)
	require.NoError(t, filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		sums[p] = sha256.Sum256(b)
		return err
	}))
	return sums
}

// Exercise the daemon entry point and real miner on an independent chain.
// The source is never used to open the restored directory or vice versa.
func TestSnapshotLifecycle(t *testing.T) {
	exitDuringRestart(t, func(s *server) {
		generateRestartBlocks(t, s, 2)
		require.NoError(t, s.db.Close()) // Leave the primary checkpoint behind.
	})
	ctx := context.Background()
	p := &chaincfg.ObtcRegTestParams
	const end = 410
	srcArgs := snapshotArgs(t)
	var checkpoint, expected expiryForkState
	var extra []*btcutil.Block
	var src string
	work := t.TempDir()
	file := filepath.Join(work, "node.obs")
	withRestartNode(t, srcArgs, func(s *server) {
		generateRestartBlocks(t, s, end)
		checkpoint = restartExpiryState(t, s)
		src = blockDbPath(cfg.DbType)
		_, err := testsnapshot.Pack(ctx, src, file, p, 0)
		require.ErrorContains(t, err, "stopped ffldb")
		require.NoFileExists(t, file)
		for range 4 {
			extra = append(extra, generateRestartBlocks(t, s, 1))
		}
		expected = restartExpiryState(t, s)
	})
	original := snapshotTree(t, src)
	exported, err := testsnapshot.Pack(ctx, src, file, p, end)
	require.NoError(t, err)
	require.EqualValues(t, end-288, exported.Base)
	require.EqualValues(t, end, exported.Height)
	require.Equal(t, checkpoint.Snapshot.TipHash.String(), exported.Hash)
	ref, err := testsnapshot.State(ctx, src, p, end)
	require.NoError(t, err)
	require.Equal(t, ref.State, exported.State)
	abortSnapshotBlock(t, file, exported, extra[0])
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	_, err = testsnapshot.Pack(ctx, src, file, p, end)
	require.ErrorIs(t, err, os.ErrExist)
	_, err = testsnapshot.Pack(ctx, src, filepath.Join(src, "inside"), p, end)
	require.ErrorContains(t, err, "overlaps")
	require.Equal(t, original, snapshotTree(t, src))

	var hits atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method != "GET" || r.URL.Path != "/checkpoint" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write(data)
	}))
	defer remote.Close()
	args := append(snapshotArgs(t), "--snapshotsource="+remote.URL+"/checkpoint", "--snapshotpin="+exported.Pin)
	var dst string
	withRestartNode(t, args, func(s *server) {
		dst = blockDbPath(cfg.DbType)
		require.NotEqual(t, src, dst)
		require.Equal(t, checkpoint, restartExpiryState(t, s))
		_, err := s.chain.BlockByHeight(1)
		require.Error(t, err)
		anchor, err := s.chain.BlockByHeight(exported.Base)
		require.NoError(t, err)
		info, err := s.chain.ChainInfo()
		require.NoError(t, err)
		require.Equal(t, exported.Base, info.PruneHeight)
		// The parent of the retained base is absent. A deeper detach must
		// fail before publishing even its first transition.
		require.Error(t, s.chain.InvalidateBlock(anchor.Hash()))
		require.Equal(t, checkpoint, restartExpiryState(t, s))
		for _, b := range extra {
			main, orphan, err := s.chain.ProcessBlock(btcutil.NewBlock(b.MsgBlock().Copy()), blockchain.BFNone)
			require.NoError(t, err)
			require.True(t, main)
			require.False(t, orphan)
		}
		require.Equal(t, expected, restartExpiryState(t, s))
	})
	require.EqualValues(t, 1, hits.Load())
	remote.Close()
	before, err := testsnapshot.State(ctx, dst, p, 0)
	require.NoError(t, err)
	require.NotNil(t, before.Mirror)
	require.Equal(t, before.Height, before.Mirror.Height)
	require.Equal(t, before.Rows, before.Mirror.Rows)
	require.Equal(t, before.Root, before.Mirror.Root)
	want, err := testsnapshot.State(ctx, src, p, 0)
	require.NoError(t, err)
	require.Equal(t, want.State, before.State)
	// Refuse to re-pin or replace a pre-existing store.
	saved := snapshotTree(t, dst)
	badArgs := slices.Clone(args)
	badArgs[len(badArgs)-1] = "--snapshotpin=" + fmt.Sprintf("%d:%x:%s", len(data), sha256.Sum256([]byte("other")), exported.State)
	os.Args = badArgs
	require.Error(t, btcdMain(nil))
	require.Equal(t, saved, snapshotTree(t, dst))
	os.Args = slices.Clone(args[:len(args)-2])
	require.ErrorContains(t, btcdMain(nil), "experimental build")

	// Disconnect through the advertised end into the replayed interval.
	// The restart uses a closed HTTP server, so redownloading cannot pass.
	var first *btcutil.Block
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, expected, restartExpiryState(t, s))
		first, err = s.chain.BlockByHeight(end - 1)
		require.NoError(t, err)
		require.NoError(t, s.chain.InvalidateBlock(first.Hash()))
		require.EqualValues(t, end-2, s.chain.BestSnapshot().Height)
	})
	withRestartNode(t, args, func(s *server) {
		require.EqualValues(t, end-2, s.chain.BestSnapshot().Height)
		require.NoError(t, s.chain.ReconsiderBlock(first.Hash()))
		require.Equal(t, expected, restartExpiryState(t, s))
	})
	restored, err := testsnapshot.State(ctx, dst, p, 0)
	require.NoError(t, err)
	require.Equal(t, before.State, restored.State)
	runInterruptedNode(t, args)
	withRestartDB(t, func(db database.DB) {
		tip, err := blockchain.BestSnapshotFromDB(db)
		require.NoError(t, err)
		require.EqualValues(t, end+6, tip.Height)
		require.Equal(t, expected.Snapshot.TipHash, *tip.UTXOStateHash)
	})
	_, err = testsnapshot.State(ctx, dst, p, 0)
	require.Error(t, err, "do not publish an unflushed primary")
	var mined *btcutil.Block
	withRestartNode(t, args, func(s *server) {
		require.EqualValues(t, end+6, s.chain.BestSnapshot().Height)
		mined = generateRestartBlocks(t, s, 1)
		require.EqualValues(t, end+7, mined.Height())
	})
	final, err := testsnapshot.State(ctx, dst, p, 0)
	require.NoError(t, err)
	require.Equal(t, mined.Hash().String(), final.Mirror.Hash)
	require.Equal(t, final.Root, final.Mirror.Root)
	require.EqualValues(t, 1, hits.Load())
	require.Equal(t, original, snapshotTree(t, src))
	disk, err := os.ReadFile(file)
	require.NoError(t, err)
	require.True(t, bytes.Equal(data, disk))
}

// Fail the outer transaction after the real manager has staged both
// indexes, the new best state, block mapping and spend journal.
type abortMirrorCommit struct {
	blockchain.IndexManager
	failure error
}

func (m abortMirrorCommit) ConnectBlock(tx database.Tx, b *btcutil.Block, spent []blockchain.SpentTxOut) error {
	if err := m.IndexManager.ConnectBlock(tx, b, spent); err != nil {
		return err
	}
	return m.failure
}

func abortSnapshotBlock(t *testing.T, file string, exported testsnapshot.Report, b *btcutil.Block) {
	t.Helper()
	ctx := context.Background()
	p := &chaincfg.ObtcRegTestParams
	pin, err := testsnapshot.ParsePin(exported.Pin)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "abort")
	db, _, err := testsnapshot.Open(ctx, path, p, file, pin)
	require.NoError(t, err)
	idx, err := expiryindex.NewExpiryIndex(db, p)
	require.NoError(t, err)
	primary := indexers.NewManager(db, []indexers.Indexer{idx})
	failure := errors.New("injected final transaction error")
	manager := abortMirrorCommit{testsnapshot.WithMirror(db, p, primary, idx), failure}
	chain, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: p, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
		IndexManager: manager, ReapPrefixSource: idx,
		IndexManagerSetup: func(c *blockchain.BlockChain) error {
			idx.SetChainAccessor(blockchain.NewExpiryChainAccessor(c))
			return nil
		},
	})
	require.NoError(t, err)
	_, _, err = chain.ProcessBlock(btcutil.NewBlock(b.MsgBlock().Copy()), blockchain.BFNone)
	require.ErrorIs(t, err, failure)
	require.Equal(t, exported.Height, chain.BestSnapshot().Height)
	require.Equal(t, exported.Hash, chain.BestSnapshot().Hash.String())
	require.NoError(t, db.Close())
	persisted, err := testsnapshot.State(ctx, path, p, 0)
	require.NoError(t, err)
	require.Equal(t, exported.State, persisted.State)
	require.NotNil(t, persisted.Mirror)
	require.Equal(t, exported.Hash, persisted.Mirror.Hash)
	require.Equal(t, exported.Root, persisted.Mirror.Root)
}
