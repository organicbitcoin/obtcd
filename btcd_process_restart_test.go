// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Use the node's normal startup and shutdown paths with private regtest data.
func withRestartNode(t *testing.T, args []string, check func(*server)) {
	t.Helper()
	os.Args = args
	ready := make(chan *server)
	done := make(chan error, 1)
	go func() { done <- btcdMain(ready) }()
	select {
	case err := <-done:
		t.Fatalf("exited before restart checks: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("waiting for regtest node")
	case s := <-ready:
		defer func() {
			err := s.Stop()
			select {
			case result := <-done:
				require.NoError(t, err)
				require.NoError(t, result)
			case <-time.After(30 * time.Second):
				t.Fatal("waiting for regtest shutdown")
			}
		}()
		require.Zero(t, s.ConnectedCount())
		check(s)
	}
}

// Open the stopped node's store only for the duration of a check.
func withRestartDB(t *testing.T, check func(database.DB)) {
	t.Helper()
	db, err := database.Open(cfg.DbType, blockDbPath(cfg.DbType), activeNetParams.Net)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	check(db)
}

func interruptFilterDrop(t *testing.T) {
	t.Helper()
	withRestartDB(t, func(db database.DB) {
		stop := make(chan struct{})
		wrapped := interruptedStartupDB{db, stop, blockchain.ErrInterruptRequested}
		require.ErrorIs(t, indexers.DropCfIndex(wrapped, stop), blockchain.ErrInterruptRequested)
	})
}

func generateRestartBlocks(t *testing.T, s *server, count uint32) *btcutil.Block {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hashes, err := s.cpuMiner.GenerateNBlocksWithCancel(count, ctx.Done())
	require.NoError(t, err)
	require.Len(t, hashes, int(count))
	block, err := s.chain.BlockByHash(hashes[len(hashes)-1])
	require.NoError(t, err)
	return block
}

func restartMiningArgs(t *testing.T) []string {
	t.Helper()
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	return append(nodeMainArgs(t), "--miningaddr="+addr.EncodeAddress())
}

func restartNodeArgs(t *testing.T) []string {
	t.Helper()
	return append(restartMiningArgs(t), "--txindex", "--addrindex", "--expiryindex")
}

func restartExpiryState(t *testing.T, s *server) expiryForkState {
	t.Helper()
	return readExpiryForkState(t, &rpcServer{cfg: rpcserverConfig{
		Chain: s.chain, ExpiryIndex: s.expiryIndex,
	}})
}

const (
	restartChildEnv  = "OBTCD_TEST_UNCLEAN_RESTART"
	restartChildExit = 37
)

// Only the subprocess exits without running the usual node cleanup.
func exitDuringRestart(t *testing.T, prepare func(*server)) {
	t.Helper()
	if os.Getenv(restartChildEnv) != t.Name() {
		return
	}
	dir, err := os.Getwd()
	require.NoError(t, err)
	defaultHomeDir = dir
	require.Greater(t, len(os.Args), 3)
	require.Equal(t, "--", os.Args[2])
	withRestartNode(t, os.Args[3:], func(s *server) {
		prepare(s)
		os.Exit(restartChildExit)
	})
	t.Fatal("child did not exit at the write boundary")
}

func runInterruptedNode(t *testing.T, args []string) {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, append([]string{"-test.run=^" + t.Name() + "$", "--"}, args...)...)
	cmd.Dir = defaultHomeDir
	cmd.Env = append(os.Environ(), restartChildEnv+"="+t.Name())
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", out)
	require.Equal(t, restartChildExit, exit.ExitCode(), "%s", out)
}

// The child writes the first block with a REAP transaction, then
// exits without running Stop or Close. The parent keeps the database.
func TestNodeProcessRestart(t *testing.T) {
	const replay = "replay.block"
	exitDuringRestart(t, func(s *server) {
		require.EqualValues(t, 144, s.chain.BestSnapshot().Height)
		block := generateRestartBlocks(t, s, 1)
		require.EqualValues(t, 145, s.chain.BestSnapshot().Height)
		require.Len(t, block.Transactions(), 2)
		raw, err := block.Bytes()
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(replay, raw, 0600))
	})
	args := restartNodeArgs(t)
	var before, after expiryForkState
	withRestartNode(t, args, func(s *server) {
		generateRestartBlocks(t, s, 144)
		before = restartExpiryState(t, s)
	})
	file := filepath.Join(blockDbPath(cfg.DbType), "000000000.fdb")
	committed, err := os.ReadFile(file)
	require.NoError(t, err)
	runInterruptedNode(t, args)
	raw, err := os.ReadFile(filepath.Join(defaultHomeDir, replay))
	require.NoError(t, err)
	block, err := btcutil.NewBlockFromBytes(raw)
	require.NoError(t, err)
	unflushed, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Greater(t, len(unflushed), len(committed))
	require.Equal(t, committed, unflushed[:len(committed)])

	withRestartNode(t, args, func(s *server) {
		require.Equal(t, before, restartExpiryState(t, s))
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, committed, data)
		need, err := s.chain.NeedsBlock(block.Hash())
		require.NoError(t, err)
		require.True(t, need)
		checkRestartIndexes(t, s, block, blockMissing)
		orphan, err := s.syncManager.ProcessBlock(block, blockchain.BFNone)
		require.NoError(t, err)
		require.False(t, orphan)
		checkRestartIndexes(t, s, block, blockActive)
		after = restartExpiryState(t, s)
		require.Equal(t, *block.Hash(), after.Snapshot.TipHash)
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, after, restartExpiryState(t, s))
		best, err := blockchain.BestSnapshotFromDB(s.db)
		require.NoError(t, err)
		require.Equal(t, block.Hash(), best.UTXOStateHash)
		need, err := s.chain.NeedsBlock(block.Hash())
		require.NoError(t, err)
		require.False(t, need)
		checkRestartIndexes(t, s, block, blockActive)
	})
	restored, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, unflushed, restored)
}

type restartBlockState uint8

const (
	blockMissing restartBlockState = iota
	blockDetached
	blockActive
)

// The block body, optional indexes and UTXO view must agree on every
// reopen. Check both the new output and the output it replaces.
func checkRestartIndexes(t *testing.T, s *server, block *btcutil.Block, state restartBlockState) {
	t.Helper()
	require.Len(t, block.Transactions(), 2)
	connected := state == blockActive
	want := 0
	if connected {
		want = len(block.Transactions())
	}
	have, err := s.chain.HaveBlock(block.Hash())
	require.NoError(t, err)
	require.Equal(t, state != blockMissing, have)
	require.Equal(t, connected, s.chain.MainChainHasBlock(block.Hash()))
	for _, tx := range block.Transactions() {
		got, hash, err := s.txIndex.FetchTransaction(tx.Hash())
		require.NoError(t, err)
		if connected {
			require.Equal(t, block.Hash(), hash)
			require.NotNil(t, got)
			require.Equal(t, tx.Hash(), got.Hash())
		} else {
			require.Nil(t, got)
			require.Nil(t, hash)
		}
	}
	regions, skipped, err := s.addrIndex.TxRegionsForAddress(nil, cfg.miningAddrs[0], 0, 1000, false)
	require.NoError(t, err)
	require.Zero(t, skipped)
	var matches []database.BlockRegion
	for _, region := range regions {
		if *region.Hash == *block.Hash() {
			matches = append(matches, region)
		}
	}
	require.Len(t, matches, want)
	for i, region := range matches {
		tx := block.Transactions()[i]
		indexed, err := s.txIndex.TxBlockRegion(tx.Hash())
		require.NoError(t, err)
		require.Equal(t, indexed, &region)
	}
	filter, err := s.cfIndex.FilterByBlockHash(block.Hash(), wire.GCSFilterRegular)
	require.NoError(t, err)
	require.Equal(t, connected, len(filter) != 0)
	header, err := s.cfIndex.FilterHeaderByBlockHash(block.Hash(), wire.GCSFilterRegular)
	require.NoError(t, err)
	require.Equal(t, connected, len(header) != 0)
	spend := block.Transactions()[1]
	require.Len(t, spend.MsgTx().TxIn, 1)
	old := spend.MsgTx().TxIn[0].PreviousOutPoint
	created := wire.OutPoint{Hash: *spend.Hash()}
	for op, unspent := range map[wire.OutPoint]bool{old: !connected, created: connected} {
		entry, err := s.chain.FetchUtxoEntry(op)
		require.NoError(t, err)
		require.Equal(t, unspent, entry != nil && !entry.IsSpent(), op)
	}
}

// Keep both bodies in the block store while the operator detaches
// and later restores a two-block branch across clean shutdowns.
func TestNodeBranchRestart(t *testing.T) {
	args := restartNodeArgs(t)
	var first, last *btcutil.Block
	var before, after expiryForkState
	withRestartNode(t, args, func(s *server) {
		generateRestartBlocks(t, s, 144)
		before = restartExpiryState(t, s)
		first = generateRestartBlocks(t, s, 1)
		last = generateRestartBlocks(t, s, 1)
		after = restartExpiryState(t, s)
	})
	path := filepath.Join(blockDbPath(cfg.DbType), "000000000.fdb")
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	check := func(s *server, want expiryForkState, state restartBlockState) {
		t.Helper()
		require.Equal(t, want, restartExpiryState(t, s))
		for _, b := range []*btcutil.Block{first, last} {
			checkRestartIndexes(t, s, b, state)
			need, err := s.chain.NeedsBlock(b.Hash())
			require.NoError(t, err)
			require.False(t, need)
		}
	}
	withRestartNode(t, args, func(s *server) {
		check(s, after, blockActive)
		require.NoError(t, s.chain.InvalidateBlock(first.Hash()))
		check(s, before, blockDetached)
	})
	withRestartNode(t, args, func(s *server) {
		check(s, before, blockDetached)
		require.NoError(t, s.chain.ReconsiderBlock(first.Hash()))
		check(s, after, blockActive)
	})
	withRestartNode(t, args, func(s *server) {
		check(s, after, blockActive)
	})
	restored, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, restored)
}

// Flush only the database cache in the child. This makes the gap
// between a committed tip and an older UTXO checkpoint deterministic
// without waiting for ffldb's timer or filling its entire write cache.
func TestNodeCheckpointRestart(t *testing.T) {
	exitDuringRestart(t, func(s *server) {
		generateRestartBlocks(t, s, 2)
		require.NoError(t, s.db.Close())
	})

	args := restartNodeArgs(t)
	var base *btcutil.Block
	withRestartNode(t, args, func(s *server) {
		base = generateRestartBlocks(t, s, 144)
	})
	runInterruptedNode(t, args)
	db, err := database.Open(cfg.DbType, blockDbPath(cfg.DbType), chaincfg.ObtcRegTestParams.Net)
	require.NoError(t, err)
	stale, err := blockchain.BestSnapshotFromDB(db)
	require.NoError(t, db.Close())
	require.NoError(t, err)
	require.EqualValues(t, 146, stale.Height)
	require.Equal(t, base.Hash(), stale.UTXOStateHash)

	// The tip can be readable while the recovery point or a subsequent
	// replay block is missing a record. Neither normal startup nor an
	// explicit rebuild should advance any index from this partial restore.
	var first *chainhash.Hash
	var indexed expiryForkState
	withRestartDB(t, func(db database.DB) {
		first, err = blockchain.HashByHeightFromDB(db, 145)
		require.NoError(t, err)
		idx, err := expiryindex.NewExpiryIndex(db, activeNetParams.Params)
		require.NoError(t, err)
		indexed = readExpiryIndexState(t, idx)
	})
	rebuild := append(slices.Clone(args), "--reindex-expiry")
	for _, tc := range []struct {
		name, bucket string
		hash         *chainhash.Hash
	}{
		{"journal", "spendjournal", first},
		{"anchor", "hashidx", base.Hash()},
		{"replay", "hashidx", first},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var saved []byte
			withRestartDB(t, func(db database.DB) {
				require.NoError(t, db.Update(func(tx database.Tx) error {
					bucket := tx.Metadata().Bucket([]byte(tc.bucket))
					saved = slices.Clone(bucket.Get(tc.hash[:]))
					require.NotEmpty(t, saved)
					return bucket.Delete(tc.hash[:])
				}))
			})
			for _, startup := range [][]string{args, rebuild} {
				err := requireNodeStartupError(t, startup)
				require.True(t, database.IsCorruption(err), "%v", err)
				require.ErrorContains(t, err, tc.hash.String())
				withRestartDB(t, func(db database.DB) {
					after, err := blockchain.BestSnapshotFromDB(db)
					require.NoError(t, err)
					require.Equal(t, stale, after)
					idx, err := expiryindex.NewExpiryIndex(db, activeNetParams.Params)
					require.NoError(t, err)
					require.Equal(t, indexed, readExpiryIndexState(t, idx))
				})
			}
			withRestartDB(t, func(db database.DB) {
				require.NoError(t, db.Update(func(tx database.Tx) error {
					return tx.Metadata().Bucket([]byte(tc.bucket)).Put(tc.hash[:], saved)
				}))
			})
		})
	}
	var recovered expiryForkState
	for i := 0; i < 2; i++ {
		withRestartNode(t, args, func(s *server) {
			tip, err := blockchain.BestSnapshotFromDB(s.db)
			require.NoError(t, err)
			require.Equal(t, stale.Hash, tip.Hash)
			require.Equal(t, stale.TotalTxns, tip.TotalTxns)
			require.Equal(t, &tip.Hash, tip.UTXOStateHash)
			for height := int32(145); height <= 146; height++ {
				block, err := s.chain.BlockByHeight(height)
				require.NoError(t, err)
				checkRestartIndexes(t, s, block, blockActive)
			}
			state := restartExpiryState(t, s)
			if i == 0 {
				recovered = state
			} else {
				require.Equal(t, recovered, state)
			}
		})
	}
}

// An operator can stop maintaining optional indexes, switch branches
// and later enable them again. The old branch and its spend journals
// are no longer active when the indexes need to undo those entries.
func TestNodeOfflineIndexCatchup(t *testing.T) {
	args := restartMiningArgs(t)
	indexed := append(slices.Clone(args), "--addrindex", "--expiryindex")
	var old, replacement *btcutil.Block
	var shorter, longer expiryForkState
	withRestartNode(t, indexed, func(s *server) {
		old = generateRestartBlocks(t, s, 145)
		checkRestartIndexes(t, s, old, blockActive)
		shorter = restartExpiryState(t, s)
	})
	withRestartNode(t, append(slices.Clone(args), "--nocfilters", "--expiryindex"), func(s *server) {
		require.Nil(t, s.txIndex)
		require.Nil(t, s.addrIndex)
		require.Nil(t, s.cfIndex)
		require.NoError(t, s.chain.InvalidateBlock(old.Hash()))
		replacement = generateRestartBlocks(t, s, 1)
		require.NotEqual(t, old.Hash(), replacement.Hash())
		require.Len(t, replacement.Transactions(), 2)
		require.Equal(t, old.Transactions()[1].Hash(), replacement.Transactions()[1].Hash())
		generateRestartBlocks(t, s, 2)
		longer = restartExpiryState(t, s)
	})
	check := func(s *server, want expiryForkState, active, detached *btcutil.Block) {
		t.Helper()
		require.Equal(t, want, restartExpiryState(t, s))
		checkReplacedIndexes(t, s, active, detached)
	}
	withRestartNode(t, indexed, func(s *server) {
		check(s, longer, replacement, old)
		require.NoError(t, s.chain.ReconsiderBlock(old.Hash()))
		require.NoError(t, s.chain.InvalidateBlock(replacement.Hash()))
		check(s, shorter, old, replacement)
		require.NoError(t, s.chain.ReconsiderBlock(replacement.Hash()))
		check(s, longer, replacement, old)
	})
	withRestartNode(t, indexed, func(s *server) {
		check(s, longer, replacement, old)
	})

	// Keep only the transaction index online across another switch.
	// Its block IDs can now refer to a different branch by the time
	// the address index is asked to undo its old rows.
	txOnly := append(slices.Clone(args), "--txindex", "--nocfilters", "--expiryindex")
	for _, step := range []struct {
		want             expiryForkState
		active, detached *btcutil.Block
	}{
		{shorter, old, replacement},
		{longer, replacement, old},
	} {
		withRestartNode(t, txOnly, func(s *server) {
			require.NotNil(t, s.txIndex)
			require.Nil(t, s.addrIndex)
			require.Nil(t, s.cfIndex)
			if step.active == old {
				require.NoError(t, s.chain.InvalidateBlock(replacement.Hash()))
			} else {
				require.NoError(t, s.chain.ReconsiderBlock(replacement.Hash()))
			}
			require.Equal(t, step.want, restartExpiryState(t, s))
			_, hash, err := s.txIndex.FetchTransaction(step.active.Transactions()[1].Hash())
			require.NoError(t, err)
			require.Equal(t, step.active.Hash(), hash)
		})
		before := readRestartLedger(t)
		for range 2 {
			withRestartNode(t, indexed, func(s *server) {
				check(s, step.want, step.active, step.detached)
			})
			require.Equal(t, before, readRestartLedger(t))
		}
	}
}

// The selection flag can change across restarts without a rebuild.
// Commitments continue to track the parent state in both modes.
func TestNodeOptionalExpirySelection(t *testing.T) {
	args := restartMiningArgs(t)
	var pending expiryForkState
	var first *btcutil.Block
	checkCommitment := func(block *btcutil.Block, parent expiryForkState) {
		t.Helper()
		_, root, found := expiryindex.ExtractExpiryCommitment(block.Transactions()[0])
		require.True(t, found)
		require.Equal(t, parent.Snapshot.Root, root)
		require.Equal(t, parent.Snapshot.TipHash, block.MsgBlock().Header.PrevBlock)
	}
	withRestartNode(t, args, func(s *server) {
		first = generateRestartBlocks(t, s, 1)
		generateRestartBlocks(t, s, 143)
		before := restartExpiryState(t, s)
		block := generateRestartBlocks(t, s, 1)
		require.Len(t, block.Transactions(), 1)
		checkCommitment(block, before)
		pending = restartExpiryState(t, s)
		require.EqualValues(t, 145, pending.Snapshot.TipHeight)
	})
	var after expiryForkState
	withRestartNode(t, append(slices.Clone(args), "--expiryindex"), func(s *server) {
		require.Equal(t, pending, restartExpiryState(t, s))
		block := generateRestartBlocks(t, s, 1)
		require.Len(t, block.Transactions(), 2)
		checkCommitment(block, pending)
		inputs := block.Transactions()[1].MsgTx().TxIn
		require.Len(t, inputs, 2)
		require.Equal(t, *first.Transactions()[0].Hash(), inputs[0].PreviousOutPoint.Hash)
		after = restartExpiryState(t, s)
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, after, restartExpiryState(t, s))
		block := generateRestartBlocks(t, s, 1)
		require.Len(t, block.Transactions(), 1)
		checkCommitment(block, after)
	})
}

// Persist only the first step of a two-block detach or reattach. A new
// process must be able to repeat the original command from that point.
func TestNodeInterruptedBranchRestart(t *testing.T) {
	const target = "OBTCD_TEST_BRANCH_ROOT"
	exitDuringRestart(t, func(s *server) {
		root, err := chainhash.NewHashFromStr(os.Getenv(target))
		require.NoError(t, err)
		s.chain.Subscribe(func(n *blockchain.Notification) {
			if n.Type != blockchain.NTBlockConnected && n.Type != blockchain.NTBlockDisconnected {
				return
			}
			require.Equal(t, *root, s.chain.BestSnapshot().Hash)
			require.NoError(t, s.db.Close())
			os.Exit(restartChildExit)
		})
		switch s.chain.BestSnapshot().Height {
		case 146:
			require.NoError(t, s.chain.InvalidateBlock(root))
		case 144:
			require.NoError(t, s.chain.ReconsiderBlock(root))
		}
		t.Fatal("no intermediate branch notification")
	})

	args := restartNodeArgs(t)
	var first, last *btcutil.Block
	var base, middle, final expiryForkState
	withRestartNode(t, args, func(s *server) {
		generateRestartBlocks(t, s, 144)
		base = restartExpiryState(t, s)
		first = generateRestartBlocks(t, s, 1)
		middle = restartExpiryState(t, s)
		last = generateRestartBlocks(t, s, 1)
		final = restartExpiryState(t, s)
	})
	t.Setenv(target, first.Hash().String())
	for _, detach := range []bool{true, false} {
		runInterruptedNode(t, args)
		withRestartNode(t, args, func(s *server) {
			require.Equal(t, middle, restartExpiryState(t, s))
			checkRestartIndexes(t, s, first, blockActive)
			checkRestartIndexes(t, s, last, blockDetached)
			if detach {
				require.NoError(t, s.chain.InvalidateBlock(first.Hash()))
				require.Equal(t, base, restartExpiryState(t, s))
				checkRestartIndexes(t, s, first, blockDetached)
			} else {
				require.NoError(t, s.chain.ReconsiderBlock(first.Hash()))
				require.Equal(t, final, restartExpiryState(t, s))
				checkRestartIndexes(t, s, last, blockActive)
			}
		})
	}
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, final, restartExpiryState(t, s))
		checkRestartIndexes(t, s, first, blockActive)
		checkRestartIndexes(t, s, last, blockActive)
	})
}

// A rebuild must use the replayed UTXO set. The cache on disk predates
// both the first refund at 145 and the next spend of that refund at 289.
func TestNodeCheckpointReindex(t *testing.T) {
	exitDuringRestart(t, func(s *server) {
		generateRestartBlocks(t, s, 146)
		require.NoError(t, s.db.Close())
	})
	args := restartNodeArgs(t)
	var base *btcutil.Block
	withRestartNode(t, args, func(s *server) {
		base = generateRestartBlocks(t, s, 144)
	})
	runInterruptedNode(t, args)
	var want expiryForkState
	var intermediate *chainhash.Hash
	withRestartDB(t, func(db database.DB) {
		snapshot, err := blockchain.BestSnapshotFromDB(db)
		require.NoError(t, err)
		require.EqualValues(t, 290, snapshot.Height)
		require.Equal(t, base.Hash(), snapshot.UTXOStateHash)
		intermediate, err = blockchain.HashByHeightFromDB(db, 145)
		require.NoError(t, err)
		idx, err := expiryindex.NewExpiryIndex(db, activeNetParams.Params)
		require.NoError(t, err)
		want = readExpiryIndexState(t, idx)
		require.Equal(t, snapshot.Hash, want.Snapshot.TipHash)
	})

	// Losing the marker or restoring a newer marker must not
	// relabel the height 144 table or rebuild the index from it.
	rebuild := append(slices.Clone(args), "--reindex-expiry")
	marker := []byte("utxostateconsistency")
	for _, restored := range []*chainhash.Hash{nil, &want.Snapshot.TipHash, intermediate} {
		withRestartDB(t, func(db database.DB) {
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if restored == nil {
					return tx.Metadata().Delete(marker)
				}
				return tx.Metadata().Put(marker, restored[:])
			}))
		})
		err := requireNodeStartupError(t, rebuild)
		require.True(t, database.IsCorruption(err), "%v", err)
		if restored == nil {
			require.ErrorContains(t, err, want.Snapshot.TipHash.String())
		} else {
			require.ErrorContains(t, err, restored.String())
		}
		withRestartDB(t, func(db database.DB) {
			snapshot, err := blockchain.BestSnapshotFromDB(db)
			require.NoError(t, err)
			require.Equal(t, restored, snapshot.UTXOStateHash)
			idx, err := expiryindex.NewExpiryIndex(db, activeNetParams.Params)
			require.NoError(t, err)
			require.Equal(t, want, readExpiryIndexState(t, idx))
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return tx.Metadata().Put(marker, base.Hash()[:])
			}))
		})
	}

	for _, startup := range [][]string{rebuild, args} {
		withRestartNode(t, startup, func(s *server) {
			require.Equal(t, want, restartExpiryState(t, s))
			tip, err := blockchain.BestSnapshotFromDB(s.db)
			require.NoError(t, err)
			require.Equal(t, &want.Snapshot.TipHash, tip.UTXOStateHash)
			first, err := s.chain.BlockByHeight(145)
			require.NoError(t, err)
			next, err := s.chain.BlockByHeight(289)
			require.NoError(t, err)
			require.Len(t, first.Transactions(), 2)
			require.Len(t, next.Transactions(), 2)
			refund := wire.OutPoint{Hash: *first.Transactions()[1].Hash()}
			var spent []wire.OutPoint
			for _, in := range next.Transactions()[1].MsgTx().TxIn {
				spent = append(spent, in.PreviousOutPoint)
			}
			require.Contains(t, spent, refund)
			entry, err := s.chain.FetchUtxoEntry(refund)
			require.NoError(t, err)
			require.True(t, entry == nil || entry.IsSpent())
		})
	}
}

// Roll over small files and prune the stopped fixture through ffldb.
// An explicit rebuild has the UTXO checkpoint but no early block bodies.
func TestNodePrunedExpiryRestart(t *testing.T) {
	const fileSize = 8192
	checkHistory := func(s *server, first int32) {
		t.Helper()
		rpc := &rpcServer{cfg: rpcserverConfig{Chain: s.chain, ChainParams: s.chainParams}}
		got, err := handleGetBlockChainInfo(rpc, nil, nil)
		require.NoError(t, err)
		info := got.(*btcjson.GetBlockChainInfoResult)
		require.True(t, info.Pruned)
		require.Equal(t, first, info.PruneHeight)
		require.Equal(t, s.chain.BestSnapshot().Hash.String(), info.BestBlockHash)
		checkChainInfoHelp(t, info)

		// verifychain reads the retained block bodies. Include the
		// first retained block, then cross that boundary by one.
		level := int32(0)
		verify := func(depth int32, expected bool) {
			t.Helper()
			got, err := handleVerifyChain(rpc, btcjson.NewVerifyChainCmd(&level, &depth), nil)
			require.NoError(t, err)
			require.Equal(t, expected, got)
		}
		verify(0, first <= 1)
		if first > 1 {
			retained := info.Blocks - first + 1
			verify(retained, true)
			verify(retained+1, false)
		}
	}
	base := append(restartMiningArgs(t), "--expiryindex")
	args := append(slices.Clone(base), "--prune=1536")
	var old, tip *btcutil.Block
	var firstHeight int32
	var want expiryForkState
	withRestartNode(t, args, func(s *server) {
		ffldb.TstRunWithMaxBlockFileSize(s.db, fileSize, func() {
			old = generateRestartBlocks(t, s, 145)
			tip = generateRestartBlocks(t, s, 145)
		})
		checkHistory(s, 0)
		want = restartExpiryState(t, s)
	})
	withRestartDB(t, func(db database.DB) {
		ffldb.TstRunWithMaxBlockFileSize(db, fileSize, func() {
			var removed []chainhash.Hash
			err := db.Update(func(tx database.Tx) error {
				var err error
				removed, err = tx.PruneBlocks(2 * fileSize)
				return err
			})
			require.NoError(t, err)
			require.Contains(t, removed, *old.Hash())
			require.NotContains(t, removed, *tip.Hash())
			// This fixture has a single branch starting at genesis.
			firstHeight = int32(len(removed))
		})
	})
	require.NoFileExists(t, filepath.Join(blockDbPath(cfg.DbType), "000000000.fdb"))
	require.ErrorContains(t, requireNodeStartupError(t, base), "--prune")
	require.ErrorContains(t, requireNodeStartupError(t, append(slices.Clone(args), "--nocfilters")), "--dropcfindex")
	withRestartNode(t, append(slices.Clone(args), "--reindex-expiry"), func(s *server) {
		require.Equal(t, want, restartExpiryState(t, s))
		checkHistory(s, firstHeight)
		rpc := &rpcServer{cfg: rpcserverConfig{DB: s.db, Chain: s.chain}}
		raw := 0
		_, err := handleGetBlock(rpc, btcjson.NewGetBlockCmd(old.Hash().String(), &raw), nil)
		requireQueryCode(t, err, btcjson.ErrRPCBlockNotFound)
		encoded, err := handleGetBlock(rpc, btcjson.NewGetBlockCmd(tip.Hash().String(), &raw), nil)
		require.NoError(t, err)
		expected, err := messageToHex(tip.MsgBlock())
		require.NoError(t, err)
		require.Equal(t, expected, encoded)
		filter, err := s.cfIndex.FilterByBlockHash(old.Hash(), wire.GCSFilterRegular)
		require.NoError(t, err)
		require.NotEmpty(t, filter)
		tip = generateRestartBlocks(t, s, 1)
		want = restartExpiryState(t, s)
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, want, restartExpiryState(t, s))
		require.Equal(t, *tip.Hash(), s.chain.BestSnapshot().Hash)
		first, err := s.chain.BlockByHeight(firstHeight)
		require.NoError(t, err)
		_, err = s.chain.BlockByHeight(firstHeight - 1)
		require.True(t, rpcBlockMissing(err))
		// The parent needed for the final disconnect is gone. Check
		// that a failed rollback leaves even the newest block active.
		err = s.chain.InvalidateBlock(first.Hash())
		require.True(t, rpcBlockMissing(err), "rollback error: %v", err)
		require.Equal(t, tip.Height(), s.chain.BestSnapshot().Height)
		require.Equal(t, want, restartExpiryState(t, s))
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, *tip.Hash(), s.chain.BestSnapshot().Hash)
		require.Equal(t, want, restartExpiryState(t, s))
		// Rolling back one block less and restoring the branch works.
		next, err := s.chain.BlockHashByHeight(firstHeight + 1)
		require.NoError(t, err)
		require.NoError(t, s.chain.InvalidateBlock(next))
		require.Equal(t, firstHeight, s.chain.BestSnapshot().Height)
		checkHistory(s, firstHeight)
		require.NoError(t, s.chain.ReconsiderBlock(next))
		checkHistory(s, firstHeight)
		require.Equal(t, *tip.Hash(), s.chain.BestSnapshot().Hash)
		require.Equal(t, want, restartExpiryState(t, s))
	})

	// A stopped drop leaves a durable marker even when all of the
	// original filter buckets still exist. Rebuilding them would need
	// the historical blocks that were just pruned.
	interruptFilterDrop(t)
	bad := append(slices.Clone(args), "--reindex-expiry")
	for _, options := range [][]string{bad, append(slices.Clone(args), "--nocfilters")} {
		err := requireNodeStartupError(t, options)
		require.ErrorContains(t, err, "--dropcfindex")
		require.ErrorContains(t, err, "--nocfilters")
	}
	withRestartDB(t, func(db database.DB) {
		filter, err := indexers.NewCfIndex(db, activeNetParams.Params).FilterByBlockHash(old.Hash(), wire.GCSFilterRegular)
		require.NoError(t, err)
		require.NotEmpty(t, filter)
		idx, err := expiryindex.NewExpiryIndex(db, activeNetParams.Params)
		require.NoError(t, err)
		require.Equal(t, want, readExpiryIndexState(t, idx))
	})
	os.Args = append(slices.Clone(args), "--dropcfindex")
	require.NoError(t, btcdMain(nil))
	require.ErrorContains(t, requireNodeStartupError(t, args), "--nocfilters")
	withRestartNode(t, append(slices.Clone(args), "--nocfilters"), func(s *server) {
		require.Nil(t, s.cfIndex)
		require.Equal(t, want, restartExpiryState(t, s))
	})
}

// A configured prune target alone does not mean history has been lost.
// With complete history the manager can still finish and rebuild the index.
func TestNodeResumeFilterDrop(t *testing.T) {
	args := append(restartMiningArgs(t), "--expiryindex")
	var block *btcutil.Block
	var filter, header []byte
	var want expiryForkState
	withRestartNode(t, args, func(s *server) {
		block = generateRestartBlocks(t, s, 145)
		var err error
		filter, err = s.cfIndex.FilterByBlockHash(block.Hash(), wire.GCSFilterRegular)
		require.NoError(t, err)
		require.NotEmpty(t, filter)
		header, err = s.cfIndex.FilterHeaderByBlockHash(block.Hash(), wire.GCSFilterRegular)
		require.NoError(t, err)
		require.NotEmpty(t, header)
		want = restartExpiryState(t, s)
	})
	for _, startup := range [][]string{args, append(slices.Clone(args), "--prune=1536")} {
		interruptFilterDrop(t)
		withRestartNode(t, startup, func(s *server) {
			require.Equal(t, want, restartExpiryState(t, s))
			got, err := s.cfIndex.FilterByBlockHash(block.Hash(), wire.GCSFilterRegular)
			require.NoError(t, err)
			require.Equal(t, filter, got)
			got, err = s.cfIndex.FilterHeaderByBlockHash(block.Hash(), wire.GCSFilterRegular)
			require.NoError(t, err)
			require.Equal(t, header, got)
			require.NoError(t, s.db.View(func(tx database.Tx) error {
				require.False(t, indexers.CfIndexDropPending(tx))
				return nil
			}))
		})
	}
}

type restartLedger struct {
	Tip    blockchain.DBBestSnapshot
	Expiry expiryForkState
	UTXOs  []blockchain.UTXOSnapshotEntry
}

// Compare the entire on-disk set, including scripts, amounts, heights and
// coinbase flags. A matching tip alone would not detect a missed refund.
func readRestartLedger(t *testing.T) restartLedger {
	t.Helper()
	var result restartLedger
	withRestartDB(t, func(db database.DB) {
		best, err := blockchain.BestSnapshotFromDB(db)
		require.NoError(t, err)
		require.Equal(t, &best.Hash, best.UTXOStateHash)
		result.Tip = *best
		idx, err := expiryindex.NewExpiryIndex(db, activeNetParams.Params)
		require.NoError(t, err)
		result.Expiry = readExpiryIndexState(t, idx)
		require.Equal(t, best.Hash, result.Expiry.Snapshot.TipHash)
		amounts := make(map[wire.OutPoint]int64, len(result.Expiry.Candidates))
		for _, candidate := range result.Expiry.Candidates {
			amounts[candidate.OutPoint] = candidate.Amount
		}
		var total int64
		require.NoError(t, blockchain.ForEachUTXOInDB(db, func(entry blockchain.UTXOSnapshotEntry) error {
			amount, ok := amounts[entry.OutPoint]
			require.True(t, ok, "missing expiry row for %s", entry.OutPoint)
			require.Equal(t, entry.Amount, amount, entry.OutPoint)
			delete(amounts, entry.OutPoint)
			total += entry.Amount
			result.UTXOs = append(result.UTXOs, entry)
			return nil
		}))
		require.Empty(t, amounts)
		require.Len(t, result.UTXOs, result.Expiry.Stats.TotalUTXOs)

		// This fixture mines only coinbases and REAP transactions.
		// Fees move to the miner and the genesis output is unspendable.
		// Check the total independently of both persisted indexes.
		var issued int64
		for height := int32(1); height <= best.Height; height++ {
			issued += blockchain.CalcBlockSubsidy(height, activeNetParams.Params)
		}
		require.Equal(t, issued, total, "durable UTXO value at height %d", best.Height)
	})
	return result
}

// The refund created at 145 is spent at 289 and its successor at 433.
// Detach the entire interval, restart, then replay it from retained data.
func TestNodeRefundHistoryRestart(t *testing.T) {
	rounds := 3
	if os.Getenv("OBTC_TEST_LARGE_REORG") == "1" {
		rounds = 70
	}
	t.Run("rounds-"+strconv.Itoa(rounds), func(t *testing.T) {
		testNodeRefundHistory(t, rounds)
	})
}

func testNodeRefundHistory(t *testing.T, rounds int) {
	const lifetime = 144
	lastHeight := int32(rounds*lifetime + 1)
	if rounds == 70 {
		// Exercise refund chains long after the block subsidy reaches
		// zero, including the 64th regtest halving interval.
		require.Zero(t, blockchain.CalcBlockSubsidy(lastHeight, &chaincfg.ObtcRegTestParams))
	}
	t.Logf("replaying %d blocks across %d refund rounds through height %d", lastHeight-lifetime, rounds, lastHeight)
	args := restartNodeArgs(t)
	withRestartNode(t, args, func(s *server) {
		generateRestartBlocks(t, s, lifetime)
	})
	base := readRestartLedger(t)
	var first *chainhash.Hash
	withRestartNode(t, args, func(s *server) {
		var prev *wire.OutPoint
		for height := int32(lifetime + 1); height <= lastHeight; height += lifetime {
			step := height - s.chain.BestSnapshot().Height
			block := generateRestartBlocks(t, s, uint32(step))
			require.Equal(t, height, block.Height())
			require.Len(t, block.Transactions(), 2)
			tx := block.Transactions()[1]
			if prev == nil {
				first = block.Hash()
			} else {
				found := slices.ContainsFunc(tx.MsgTx().TxIn, func(input *wire.TxIn) bool {
					return input.PreviousOutPoint == *prev
				})
				require.True(t, found, "refund missing at height %d", height)
			}
			prev = &wire.OutPoint{Hash: *tx.Hash()}
		}
	})
	full := readRestartLedger(t)
	require.Equal(t, lastHeight, full.Tip.Height)
	withRestartNode(t, args, func(s *server) {
		require.NoError(t, s.chain.InvalidateBlock(first))
		require.Equal(t, base.Expiry, restartExpiryState(t, s))
	})
	require.Equal(t, base, readRestartLedger(t))
	withRestartNode(t, args, func(s *server) {
		require.NoError(t, s.chain.ReconsiderBlock(first))
		require.Equal(t, full.Expiry, restartExpiryState(t, s))
	})
	require.Equal(t, full, readRestartLedger(t))
}

func TestNodeExpirySchemaRestart(t *testing.T) {
	args := append(restartMiningArgs(t), "--expiryindex")
	var want expiryForkState
	withRestartNode(t, args, func(s *server) {
		generateRestartBlocks(t, s, 146)
		want = restartExpiryState(t, s)
	})
	writeVersion := func(tx database.Tx, version uint16) error {
		return tx.Metadata().Bucket([]byte("expiry-meta")).Put([]byte("version"), binary.LittleEndian.AppendUint16(nil, version))
	}
	const future = expiryindex.CurrentIndexVersion + 1
	withRestartDB(t, func(db database.DB) {
		require.NoError(t, db.Update(func(tx database.Tx) error { return writeVersion(tx, future) }))
	})
	require.ErrorContains(t, requireNodeStartupError(t, args), "newer")
	require.ErrorContains(t, requireNodeStartupError(t, append(slices.Clone(args), "--reindex-expiry")), "newer")
	withRestartDB(t, func(db database.DB) {
		idx, err := expiryindex.NewExpiryIndex(db, activeNetParams.Params)
		require.NoError(t, err)
		require.Equal(t, want, readExpiryIndexState(t, idx))
		require.NoError(t, db.Update(func(tx database.Tx) error {
			v := tx.Metadata().Bucket([]byte("expiry-meta")).Get([]byte("version"))
			require.Equal(t, binary.LittleEndian.AppendUint16(nil, future), v)
			// Model an older layout which predates the reverse index.
			// The generic index manager still has a tip at height 146.
			if err := tx.Metadata().DeleteBucket([]byte("outpoint-to-reap-strict")); err != nil {
				return err
			}
			return writeVersion(tx, expiryindex.CurrentIndexVersion-1)
		}))
	})
	for range 2 {
		withRestartNode(t, args, func(s *server) {
			require.Equal(t, want, restartExpiryState(t, s))
			require.Equal(t, want.Snapshot.TipHash, s.chain.BestSnapshot().Hash)
		})
	}
}

// A rebuild cannot use the UTXO set until the source chain can open,
// verify the operator's checkpoints and finish any outstanding replay.
func TestNodeReindexSourceRecovery(t *testing.T) {
	for _, tc := range []struct {
		key    string
		value  []byte
		reason string
	}{
		{"spendjournalversion", binary.LittleEndian.AppendUint32(nil, 2), "unsupported spend journal version"},
		{"utxosetversion", binary.LittleEndian.AppendUint32(nil, 3), "unsupported UTXO set version"},
		{"utxostateconsistency", make([]byte, chainhash.HashSize), "unknown UTXO recovery point"},
		{"checkpoint", nil, "does not match checkpoint"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			args := append(restartMiningArgs(t), "--expiryindex")
			var want expiryForkState
			withRestartNode(t, args, func(s *server) {
				generateRestartBlocks(t, s, 146)
				want = restartExpiryState(t, s)
			})

			rebuild := append(slices.Clone(args), "--reindex-expiry")
			bad := slices.Clone(rebuild)
			var original []byte
			if tc.key == "checkpoint" {
				bad = append(bad, "--addcheckpoint=145:"+want.Snapshot.TipHash.String())
			} else {
				withRestartDB(t, func(db database.DB) {
					require.NoError(t, db.Update(func(tx database.Tx) error {
						original = slices.Clone(tx.Metadata().Get([]byte(tc.key)))
						require.NotEmpty(t, original)
						return tx.Metadata().Put([]byte(tc.key), tc.value)
					}))
				})
			}
			require.ErrorContains(t, requireNodeStartupError(t, bad), tc.reason)
			withRestartDB(t, func(db database.DB) {
				idx, err := expiryindex.NewExpiryIndex(db, activeNetParams.Params)
				require.NoError(t, err)
				require.Equal(t, want, readExpiryIndexState(t, idx))
				if original != nil {
					require.NoError(t, db.Update(func(tx database.Tx) error {
						return tx.Metadata().Put([]byte(tc.key), original)
					}))
				}
			})
			for _, startup := range [][]string{rebuild, args} {
				withRestartNode(t, startup, func(s *server) {
					require.Equal(t, want, restartExpiryState(t, s))
				})
			}
		})
	}
}

// A restore can retain both the manager tip and every bucket while
// missing records at that tip. Recover using the normal offline commands.
func TestNodeOptionalIndexRepair(t *testing.T) {
	args := restartMiningArgs(t)
	startup := append(slices.Clone(args), "--txindex", "--addrindex", "--expiryindex")
	var block *btcutil.Block
	withRestartNode(t, startup, func(s *server) {
		block = generateRestartBlocks(t, s, 145)
		checkRestartIndexes(t, s, block, blockActive)
	})
	before := readRestartLedger(t)
	for _, tc := range []struct {
		drop    string
		buckets []string
		key     []byte
		reason  string
	}{
		{"--droptxindex", []string{"idbyhashidx"}, block.Hash()[:], "transaction index block ID"},
		{"--droptxindex", []string{"txbyhashidx"}, block.Transactions()[0].Hash()[:], "transaction index location"},
		// The regtest mining address is P2PKH with an all-zero payload.
		// Its level zero key includes one type byte and one level byte.
		{"--dropaddrindex", []string{"txbyaddridx"}, make([]byte, 22), "address index location"},
		{"--dropcfindex", []string{"cfindexparentbucket", "cf0headerbyhashidx"}, block.Hash()[:], "committed filter entry"},
		{"--dropcfindex", []string{"cfindexparentbucket", "cf0byhashidx"}, block.Hash()[:], "committed filter entry"},
	} {
		withRestartDB(t, func(db database.DB) {
			require.NoError(t, db.Update(func(tx database.Tx) error {
				b := tx.Metadata()
				for _, name := range tc.buckets {
					b = b.Bucket([]byte(name))
					require.NotNil(t, b)
				}
				require.NotEmpty(t, b.Get(tc.key))
				if tc.buckets[len(tc.buckets)-1] == "cf0byhashidx" {
					// A complete filter restored from the preceding
					// height is readable but belongs to another block.
					prev := block.MsgBlock().Header.PrevBlock
					row := b.Get(prev[:])
					require.NotEmpty(t, row)
					require.NotEqual(t, b.Get(tc.key), row)
					return b.Put(tc.key, row)
				}
				return b.Delete(tc.key)
			}))
		})
		require.ErrorContains(t, requireNodeStartupError(t, startup), tc.reason)
		require.Equal(t, before, readRestartLedger(t))

		os.Args = append(slices.Clone(args), tc.drop)
		require.NoError(t, btcdMain(nil))
		for range 2 {
			withRestartNode(t, startup, func(s *server) {
				checkRestartIndexes(t, s, block, blockActive)
			})
			require.Equal(t, before, readRestartLedger(t))
		}
	}
}

// Both branches carry the same refund. Verify its current location and
// check that the old block and its distinct mining reward are unindexed.
func checkReplacedIndexes(t *testing.T, s *server, active, detached *btcutil.Block) {
	t.Helper()
	require.False(t, s.chain.MainChainHasBlock(detached.Hash()))
	require.Equal(t, active.Transactions()[1].Hash(), detached.Transactions()[1].Hash())
	checkRestartIndexes(t, s, active, blockActive)
	oldReward := detached.Transactions()[0].Hash()
	region, err := s.txIndex.TxBlockRegion(oldReward)
	require.NoError(t, err)
	require.Nil(t, region)
	filter, err := s.cfIndex.FilterByBlockHash(detached.Hash(), wire.GCSFilterRegular)
	require.NoError(t, err)
	require.Empty(t, filter)
	entries, _, err := s.addrIndex.TxRegionsForAddress(nil, cfg.miningAddrs[0], 0, 1000, false)
	require.NoError(t, err)
	for _, entry := range entries {
		require.NotEqual(t, detached.Hash(), entry.Hash)
	}
}

// Interrupt a switch between two mined branches at each side of the
// fork point. The first refund has the same transaction ID on both
// branches, but the transaction and address indexes must move its location.
func TestNodeForkSwitchRestart(t *testing.T) {
	const rootEnv = "OBTCD_TEST_FORK_ROOT"
	const stepEnv = "OBTCD_TEST_FORK_STEP"
	exitDuringRestart(t, func(s *server) {
		root, err := chainhash.NewHashFromStr(os.Getenv(rootEnv))
		require.NoError(t, err)
		s.chain.Subscribe(func(n *blockchain.Notification) {
			switch os.Getenv(stepEnv) {
			case "detach":
				if n.Type != blockchain.NTBlockDisconnected || s.chain.BestSnapshot().Height != 145 {
					return
				}
			case "fork":
				if n.Type != blockchain.NTBlockDisconnected || s.chain.BestSnapshot().Height != 144 {
					return
				}
			case "attach":
				if n.Type != blockchain.NTBlockConnected || s.chain.BestSnapshot().Hash != *root {
					return
				}
			default:
				t.Fatal("missing fork switch step")
			}
			// Persist ffldb without asking the node to flush its UTXO cache.
			require.NoError(t, s.db.Close())
			os.Exit(restartChildExit)
		})
		require.NoError(t, s.chain.ReconsiderBlock(root))
		t.Fatal("fork switch completed without the requested interruption")
	})

	args := restartNodeArgs(t)
	var first, other, tip *btcutil.Block
	withRestartNode(t, args, func(s *server) {
		first = generateRestartBlocks(t, s, 145)
		generateRestartBlocks(t, s, 1)
	})
	original := readRestartLedger(t)
	withRestartNode(t, args, func(s *server) {
		require.NoError(t, s.chain.InvalidateBlock(first.Hash()))
		other = generateRestartBlocks(t, s, 1)
		tip = generateRestartBlocks(t, s, 2)
		require.NotEqual(t, first.Hash(), other.Hash())
		require.Equal(t, first.Transactions()[1].Hash(), other.Transactions()[1].Hash())
	})
	replacement := readRestartLedger(t)
	t.Setenv(rootEnv, other.Hash().String())

	for _, step := range []string{"detach", "fork", "attach"} {
		withRestartNode(t, args, func(s *server) {
			require.NoError(t, s.chain.InvalidateBlock(other.Hash()))
			require.NoError(t, s.chain.ReconsiderBlock(first.Hash()))
			checkRestartIndexes(t, s, first, blockActive)
		})
		require.Equal(t, original, readRestartLedger(t))
		t.Setenv(stepEnv, step)
		runInterruptedNode(t, args)
		withRestartNode(t, args, func(s *server) {
			switch step {
			case "detach":
				checkReplacedIndexes(t, s, first, other)
			case "fork":
				checkRestartIndexes(t, s, first, blockDetached)
				checkRestartIndexes(t, s, other, blockDetached)
			case "attach":
				checkReplacedIndexes(t, s, other, first)
			}
			// Normal delivery of the stored higher-work block must
			// finish the switch without a second manual command.
			need, err := s.chain.NeedsBlock(tip.Hash())
			require.NoError(t, err)
			require.True(t, need)
			orphan, err := s.syncManager.ProcessBlock(tip, blockchain.BFNone)
			require.NoError(t, err)
			require.False(t, orphan)
			require.Equal(t, *tip.Hash(), s.chain.BestSnapshot().Hash)
			checkReplacedIndexes(t, s, other, first)
			checkRestartIndexes(t, s, tip, blockActive)
		})
		require.Equal(t, replacement, readRestartLedger(t))
	}
}

func TestNodeFeeWindowRestart(t *testing.T) {
	args := restartMiningArgs(t)
	var previous, replacement *btcutil.Block
	var saved []byte
	withRestartNode(t, args, func(s *server) {
		previous = generateRestartBlocks(t, s, 4)
		require.Equal(t, previous.Height(), s.feeEstimator.LastKnownHeight())
	})
	withRestartDB(t, func(db database.DB) {
		saved = storedEstimate(t, db)
		require.NotEmpty(t, saved)
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, previous.Height(), s.feeEstimator.LastKnownHeight())
		require.NoError(t, s.chain.InvalidateBlock(previous.Hash()))
		replacement = generateRestartBlocks(t, s, 1)
		require.Equal(t, previous.Height(), replacement.Height())
		require.NotEqual(t, *previous.Hash(), *replacement.Hash())
	})
	// Restore only the fee cache from the earlier stop. Each database
	// component is readable and the heights match, but the tips differ.
	withRestartDB(t, func(db database.DB) {
		require.NoError(t, db.Update(func(tx database.Tx) error {
			return tx.Metadata().Put(mempool.EstimateFeeDatabaseKey, saved)
		}))
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, *replacement.Hash(), s.chain.BestSnapshot().Hash)
		fresh := mempool.NewFeeEstimator(2, 1)
		require.Equal(t, fresh.LastKnownHeight(), s.feeEstimator.LastKnownHeight())
		require.Empty(t, storedEstimate(t, s.db))
		tip := generateRestartBlocks(t, s, 1)
		require.Equal(t, tip.Height(), s.feeEstimator.LastKnownHeight())
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, replacement.Height()+1, s.feeEstimator.LastKnownHeight())
	})
}

func TestNodeReindexOptionalStartupFailure(t *testing.T) {
	for bucket, drop := range map[string]string{
		"txbyhashidx":         "--droptxindex",
		"txbyaddridx":         "--dropaddrindex",
		"cfindexparentbucket": "--dropcfindex",
	} {
		t.Run(bucket, func(t *testing.T) {
			base := restartMiningArgs(t)
			args := append(slices.Clone(base), "--txindex", "--addrindex", "--expiryindex")
			var want expiryForkState
			withRestartNode(t, args, func(s *server) {
				generateRestartBlocks(t, s, 145)
				want = restartExpiryState(t, s)
			})
			withRestartDB(t, func(db database.DB) {
				require.NoError(t, db.Update(func(tx database.Tx) error {
					return tx.Metadata().DeleteBucket([]byte(bucket))
				}))
			})
			// A restored manager tip can outlive an optional bucket.
			// Refuse startup before clearing an unrelated working index.
			reindex := append(slices.Clone(args), "--reindex-expiry")
			require.ErrorContains(t, requireNodeStartupError(t, reindex), bucket)
			withRestartDB(t, func(db database.DB) {
				idx, err := expiryindex.NewExpiryIndex(db, activeNetParams.Params)
				require.NoError(t, err)
				require.Equal(t, want, readExpiryIndexState(t, idx))
			})
			os.Args = append(slices.Clone(base), drop)
			require.NoError(t, btcdMain(nil))
			for _, startup := range [][]string{reindex, args} {
				withRestartNode(t, startup, func(s *server) {
					require.Equal(t, want, restartExpiryState(t, s))
					tip, err := s.chain.BlockByHeight(145)
					require.NoError(t, err)
					checkRestartIndexes(t, s, tip, blockActive)
				})
			}
		})
	}
}

func TestNodeTipJournalRestart(t *testing.T) {
	args := append(restartMiningArgs(t), "--expiryindex")
	var block *btcutil.Block
	var want expiryForkState
	withRestartNode(t, args, func(s *server) {
		block = generateRestartBlocks(t, s, 145)
		require.Len(t, block.Transactions(), 2)
		want = restartExpiryState(t, s)
	})
	var saved []byte
	withRestartDB(t, func(db database.DB) {
		require.NoError(t, db.Update(func(tx database.Tx) error {
			bucket := tx.Metadata().Bucket([]byte("spendjournal"))
			saved = slices.Clone(bucket.Get(block.Hash()[:]))
			require.NotEmpty(t, saved)
			return bucket.Delete(block.Hash()[:])
		}))
	})
	// Neither ordinary startup nor a requested expiry rebuild can
	// restore the missing rollback data from the current UTXO set.
	reindex := append(slices.Clone(args), "--reindex-expiry")
	for _, startup := range [][]string{args, reindex} {
		err := requireNodeStartupError(t, startup)
		require.True(t, database.IsCorruption(err), "%v", err)
		require.ErrorContains(t, err, block.Hash().String())
	}
	withRestartDB(t, func(db database.DB) {
		idx, err := expiryindex.NewExpiryIndex(db, activeNetParams.Params)
		require.NoError(t, err)
		require.Equal(t, want, readExpiryIndexState(t, idx))
		require.NoError(t, db.Update(func(tx database.Tx) error {
			return tx.Metadata().Bucket([]byte("spendjournal")).Put(block.Hash()[:], saved)
		}))
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, want, restartExpiryState(t, s))
		require.NoError(t, s.chain.InvalidateBlock(block.Hash()))
		require.Equal(t, block.Height()-1, s.chain.BestSnapshot().Height)
	})
	withRestartNode(t, args, func(s *server) {
		require.NoError(t, s.chain.ReconsiderBlock(block.Hash()))
		require.Equal(t, want, restartExpiryState(t, s))
	})
}

// A restored operator database may have a complete tip but lack undo
// records at the requested rollback point. Preserve every live index.
func TestNodeDetachRecoveryRestart(t *testing.T) {
	args := restartNodeArgs(t)
	var fork, first, last *btcutil.Block
	var base expiryForkState
	withRestartNode(t, args, func(s *server) {
		fork = generateRestartBlocks(t, s, 145)
		base = restartExpiryState(t, s)
		first = generateRestartBlocks(t, s, 1)
		last = generateRestartBlocks(t, s, 2)
	})
	before := readRestartLedger(t)
	var journal []byte
	withRestartDB(t, func(db database.DB) {
		require.NoError(t, db.Update(func(tx database.Tx) error {
			bucket := tx.Metadata().Bucket([]byte("spendjournal"))
			journal = slices.Clone(bucket.Get(fork.Hash()[:]))
			require.NotEmpty(t, journal)
			return bucket.Delete(fork.Hash()[:])
		}))
	})
	withRestartNode(t, args, func(s *server) {
		err := s.chain.InvalidateBlock(first.Hash())
		require.True(t, database.IsCorruption(err), "%v", err)
		require.ErrorContains(t, err, fork.Hash().String())
		require.Equal(t, before.Expiry, restartExpiryState(t, s))
		for _, block := range []*btcutil.Block{fork, first, last} {
			checkRestartIndexes(t, s, block, blockActive)
		}
	})
	require.Equal(t, before, readRestartLedger(t))
	withRestartDB(t, func(db database.DB) {
		require.NoError(t, db.Update(func(tx database.Tx) error {
			return tx.Metadata().Bucket([]byte("spendjournal")).Put(fork.Hash()[:], journal)
		}))
	})
	withRestartNode(t, args, func(s *server) {
		require.NoError(t, s.chain.InvalidateBlock(first.Hash()))
		require.Equal(t, base, restartExpiryState(t, s))
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, base, restartExpiryState(t, s))
		checkRestartIndexes(t, s, fork, blockActive)
		checkRestartIndexes(t, s, first, blockDetached)
		checkRestartIndexes(t, s, last, blockDetached)
		require.NoError(t, s.chain.ReconsiderBlock(first.Hash()))
	})
	require.Equal(t, before, readRestartLedger(t))
}

func TestNodeLogBlockRestart(t *testing.T) {
	args := restartNodeArgs(t)
	withRestartNode(t, args, func(s *server) {
		generateRestartBlocks(t, s, 5)
	})
	before := readRestartLedger(t)
	block := filepath.Join(blockDbPath(cfg.DbType), "000000000.fdb")
	contents, err := os.ReadFile(block)
	require.NoError(t, err)
	require.NotEmpty(t, contents)
	dir := t.TempDir()
	logFile := filepath.Join(dir, netName(activeNetParams), defaultLogFilename)
	require.NoError(t, os.MkdirAll(filepath.Dir(logFile), 0700))
	require.NoError(t, os.Link(block, logFile))
	bad := append(slices.Clone(args), "--logdir="+dir, "--debuglevel=info")
	require.ErrorContains(t, requireNodeStartupError(t, bad), "block database")
	after, err := os.ReadFile(block)
	require.NoError(t, err)
	require.Equal(t, contents, after)
	require.Equal(t, before, readRestartLedger(t))

	// Leave the alias in place. Selecting the original log directory
	// should be enough to resume mining on the same ledger.
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, before.Tip.Hash, s.chain.BestSnapshot().Hash)
		require.Equal(t, before.Expiry, restartExpiryState(t, s))
		generateRestartBlocks(t, s, 1)
	})
	require.Equal(t, before.Tip.Height+1, readRestartLedger(t).Tip.Height)
}
