// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"strconv"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// branchBlocks builds reproducible siblings distinguished by coinbase data.
func branchBlocks(t *testing.T, chain *BlockChain, parent *btcutil.Block, count int,
	tag byte) []*btcutil.Block {

	t.Helper()
	blocks := make([]*btcutil.Block, 0, count)
	for i := 0; i < count; i++ {
		block, _, err := newBlock(chain, parent, nil)
		require.NoError(t, err)
		msg := block.MsgBlock()
		in := msg.Transactions[0].TxIn[0]
		in.SignatureScript = append(in.SignatureScript, 1, tag)
		msg.Header.MerkleRoot = calcMerkleRoot(msg.Transactions)
		next := btcutil.NewBlock(msg)
		next.SetHeight(block.Height())
		_, orphan, err := chain.ProcessBlock(next, BFNoPoWCheck)
		require.NoError(t, err)
		require.False(t, orphan)
		blocks = append(blocks, next)
		parent = next
	}
	return blocks
}

func diskBranchStatus(t *testing.T, chain *BlockChain, block *btcutil.Block) blockStatus {
	t.Helper()
	var status blockStatus
	err := chain.db.View(func(tx database.Tx) error {
		key := blockIndexKey(block.Hash(), uint32(block.Height()))
		raw := tx.Metadata().Bucket(blockIndexBucketName).Get(key)
		var err error
		_, status, err = deserializeBlockRow(raw)
		return err
	})
	require.NoError(t, err)
	return status
}

func assertBranchStatus(t *testing.T, chain *BlockChain, block *btcutil.Block, invalid bool) {
	t.Helper()
	node := chain.index.LookupNode(block.Hash())
	require.NotNil(t, node)
	status := chain.index.NodeStatus(node)
	require.Equal(t, invalid, status.KnownInvalid(), "height %d", block.Height())
	require.False(t, status.KnownValid() && status.KnownInvalid())
	require.Equal(t, status, diskBranchStatus(t, chain, block), "height %d", block.Height())
}

func assertBestRecord(t *testing.T, chain *BlockChain) {
	t.Helper()
	tip := chain.bestChain.Tip()
	snapshot := chain.BestSnapshot()
	err := chain.db.View(func(tx database.Tx) error {
		state, err := deserializeBestChainState(tx.Metadata().Get(chainStateKeyName))
		if err != nil {
			return err
		}
		require.Equal(t, tip.hash, state.hash)
		require.EqualValues(t, tip.height, state.height)
		require.Equal(t, snapshot.TotalTxns, state.totalTxns)
		require.Zero(t, tip.workSum.Cmp(state.workSum), "want work %v, stored %v", tip.workSum, state.workSum)
		return nil
	})
	require.NoError(t, err)
}

func TestDisconnectStoresParentWork(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 7, 1)
	assertBestRecord(t, chain)
	for i := len(blocks) - 1; i >= 0; i-- {
		require.NoError(t, chain.InvalidateBlock(blocks[i].Hash()))
		assertBestRecord(t, chain)
	}
}

func TestInvalidateBlockAbortedIndex(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 6, 1)
	chain.indexManager = new(abortingIndex)
	require.ErrorIs(t, chain.InvalidateBlock(blocks[2].Hash()), errTestIndexAbort)
	require.Equal(t, *blocks[5].Hash(), chain.BestSnapshot().Hash)
	for _, block := range blocks {
		assertBranchStatus(t, chain, block, false)
	}
	chain.indexManager = nil
	require.NoError(t, chain.InvalidateBlock(blocks[2].Hash()))
	require.Equal(t, *blocks[1].Hash(), chain.BestSnapshot().Hash)
	for i, block := range blocks {
		assertBranchStatus(t, chain, block, i >= 2)
	}
	assertBestRecord(t, chain)
}

func TestInvalidateBlockDescendantForks(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 12, 1)
	side := branchBlocks(t, chain, blocks[4], 4, 2)
	short := branchBlocks(t, chain, blocks[3], 3, 3)
	eligible := branchBlocks(t, chain, blocks[0], 5, 4)
	root := blocks[2].Hash()
	require.NoError(t, chain.InvalidateBlock(root))
	require.Equal(t, *eligible[4].Hash(), chain.BestSnapshot().Hash)
	for _, fork := range [][]*btcutil.Block{blocks[2:], side, short} {
		for _, block := range fork {
			assertBranchStatus(t, chain, block, true)
		}
	}
	// Reconsidering a child alone cannot undo a distinct invalidation.
	require.NoError(t, chain.ReconsiderBlock(side[0].Hash()))
	assertBranchStatus(t, chain, side[0], true)
	require.Equal(t, *eligible[4].Hash(), chain.BestSnapshot().Hash)
	for i := 0; i < 10; i++ {
		require.NoError(t, chain.ReconsiderBlock(root))
		require.Equal(t, *blocks[11].Hash(), chain.BestSnapshot().Hash)
		for _, fork := range [][]*btcutil.Block{blocks, side, short, eligible} {
			for _, block := range fork {
				assertBranchStatus(t, chain, block, false)
			}
		}
		require.NoError(t, chain.InvalidateBlock(root))
		require.Equal(t, *eligible[4].Hash(), chain.BestSnapshot().Hash)
	}
}

func TestReconsiderBlockPersistsLowerWork(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 10, 1)
	side := branchBlocks(t, chain, blocks[0], 5, 2)
	require.NoError(t, chain.InvalidateBlock(side[1].Hash()))
	for _, block := range side[1:] {
		assertBranchStatus(t, chain, block, true)
	}
	require.NoError(t, chain.ReconsiderBlock(side[1].Hash()))
	require.Equal(t, *blocks[9].Hash(), chain.BestSnapshot().Hash)
	for _, block := range side {
		assertBranchStatus(t, chain, block, false)
	}
}

type abortFinalDetach struct {
	IndexManager
	height int32
}

func (m abortFinalDetach) DisconnectBlock(_ database.Tx, block *btcutil.Block, _ []SpentTxOut) error {
	if block.Height() == m.height {
		return errTestIndexAbort
	}
	return nil
}

// An earlier detach can commit before a later index write fails. The
// active prefix must still have coherent work and no failure flags.
func TestInvalidateBlockRetryFinalDetach(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 7, 1)
	root := blocks[2]
	chain.indexManager = abortFinalDetach{height: root.Height()}
	require.ErrorIs(t, chain.InvalidateBlock(root.Hash()), errTestIndexAbort)
	require.Equal(t, *root.Hash(), chain.BestSnapshot().Hash)
	assertBestRecord(t, chain)
	for _, block := range blocks {
		assertBranchStatus(t, chain, block, false)
	}

	chain.indexManager = nil
	require.NoError(t, chain.InvalidateBlock(root.Hash()))
	require.Equal(t, *blocks[1].Hash(), chain.BestSnapshot().Hash)
	for i, block := range blocks {
		assertBranchStatus(t, chain, block, i >= 2)
	}
	assertBestRecord(t, chain)

	chain.indexManager = new(abortingIndex)
	require.ErrorIs(t, chain.ReconsiderBlock(root.Hash()), errTestIndexAbort)
	require.Equal(t, *blocks[1].Hash(), chain.BestSnapshot().Hash)
	assertBestRecord(t, chain)
	chain.indexManager = nil
	require.NoError(t, chain.ReconsiderBlock(root.Hash()))
	require.Equal(t, *blocks[6].Hash(), chain.BestSnapshot().Hash)
	assertBestRecord(t, chain)
}

type abortBranchAttach struct {
	IndexManager
	height int32
}

func (m abortBranchAttach) DisconnectBlock(database.Tx, *btcutil.Block, []SpentTxOut) error {
	return nil
}

func (m abortBranchAttach) ConnectBlock(_ database.Tx, block *btcutil.Block, _ []SpentTxOut) error {
	if block.Height() == m.height {
		return errTestIndexAbort
	}
	return nil
}

func TestInvalidateBlockRetryAlternative(t *testing.T) {
	for _, height := range []int32{2, 4, 6} {
		t.Run(strconv.Itoa(int(height)), func(t *testing.T) {
			chain, p, done := utxoCacheTestChain(t.Name())
			defer done()
			active := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 8, 1)
			alt := branchBlocks(t, chain, active[0], 5, 2)
			root := active[1]
			chain.indexManager = abortBranchAttach{height: height}
			require.ErrorIs(t, chain.InvalidateBlock(root.Hash()), errTestIndexAbort)
			require.Equal(t, height-1, chain.BestSnapshot().Height)
			assertBranchStatus(t, chain, root, true)
			assertBestRecord(t, chain)

			chain.indexManager = nil
			require.NoError(t, chain.InvalidateBlock(root.Hash()))
			require.Equal(t, *alt[4].Hash(), chain.BestSnapshot().Hash)
			assertBranchStatus(t, chain, root, true)
			assertBestRecord(t, chain)
		})
	}
}

func TestReconsiderBlockRetryActiveRoot(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 8, 1)
	root := blocks[1]
	require.NoError(t, chain.InvalidateBlock(root.Hash()))
	chain.indexManager = abortBranchAttach{height: 4}
	require.ErrorIs(t, chain.ReconsiderBlock(root.Hash()), errTestIndexAbort)
	require.Equal(t, *blocks[2].Hash(), chain.BestSnapshot().Hash)
	require.True(t, chain.MainChainHasBlock(root.Hash()))
	assertBestRecord(t, chain)

	chain.indexManager = nil
	require.NoError(t, chain.ReconsiderBlock(root.Hash()))
	require.Equal(t, *blocks[7].Hash(), chain.BestSnapshot().Hash)
	assertBestRecord(t, chain)
}

func TestInvalidateBlockStorageFailure(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 7, 1)
	side := branchBlocks(t, chain, blocks[0], 4, 2)
	db := chain.db
	for _, block := range []*btcutil.Block{blocks[6], side[0]} {
		chain.db = abortCacheDB{db}
		err := chain.InvalidateBlock(block.Hash())
		chain.db = db
		require.ErrorIs(t, err, errTestIndexAbort)
		require.Equal(t, *blocks[6].Hash(), chain.BestSnapshot().Hash)
		assertBestRecord(t, chain)
		for _, branch := range [][]*btcutil.Block{blocks, side} {
			for _, b := range branch {
				assertBranchStatus(t, chain, b, false)
			}
		}
	}
	require.NoError(t, chain.InvalidateBlock(side[0].Hash()))
	chain.db = abortCacheDB{db}
	err := chain.ReconsiderBlock(side[0].Hash())
	chain.db = db
	require.ErrorIs(t, err, errTestIndexAbort)
	for _, block := range side {
		assertBranchStatus(t, chain, block, true)
	}
}

func TestReconsiderBlockSeparateFailures(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 9, 1)
	for _, order := range [][2]int{{5, 1}, {1, 5}} {
		for _, i := range order {
			require.NoError(t, chain.InvalidateBlock(blocks[i].Hash()))
		}
		// Explicit failures must survive in either order, including when
		// the child was already ineligible through the parent.
		status := diskBranchStatus(t, chain, blocks[5])
		require.NotZero(t, status&statusValidateFailed)
		require.NotZero(t, status&statusInvalidAncestor)
		require.NoError(t, chain.ReconsiderBlock(blocks[1].Hash()))
		require.Equal(t, *blocks[4].Hash(), chain.BestSnapshot().Hash)
		for i, block := range blocks {
			assertBranchStatus(t, chain, block, i >= 5)
		}
		require.NoError(t, chain.ReconsiderBlock(blocks[5].Hash()))
		require.Equal(t, *blocks[8].Hash(), chain.BestSnapshot().Hash)
		assertBestRecord(t, chain)
	}
}

func TestReconsiderBlockFallbackAfterRejection(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 14, 1)
	root := branchBlocks(t, chain, blocks[0], 1, 2)[0]
	sibling := branchBlocks(t, chain, root, 6, 3)
	// The longer fork has only passed context-free verification. Its
	// first block overclaims by one satoshi.
	bad, _, err := newBlock(chain, root, nil)
	require.NoError(t, err)
	msg := bad.MsgBlock()
	msg.Transactions[0].TxOut[0].Value++
	msg.Header.MerkleRoot = calcMerkleRoot(msg.Transactions)
	bad = btcutil.NewBlock(msg)
	accepted, orphan, err := chain.ProcessBlock(bad, BFNoPoWCheck)
	require.NoError(t, err)
	require.False(t, accepted)
	require.False(t, orphan)
	descendants := branchBlocks(t, chain, bad, 7, 4)
	require.NoError(t, chain.InvalidateBlock(root.Hash()))
	require.NoError(t, chain.InvalidateBlock(blocks[1].Hash()))
	require.Equal(t, *blocks[0].Hash(), chain.BestSnapshot().Hash)
	require.NoError(t, chain.ReconsiderBlock(root.Hash()))
	require.Equal(t, *sibling[5].Hash(), chain.BestSnapshot().Hash)
	assertBranchStatus(t, chain, bad, true)
	for _, block := range descendants {
		assertBranchStatus(t, chain, block, true)
	}
	assertBestRecord(t, chain)
}

// Subscribers run without the chain lock. A new side branch can arrive
// between two disconnections and must inherit the requested invalidation.
func TestInvalidateBlockNewDescendantWhileDetaching(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 9, 1)
	var late []*btcutil.Block
	chain.Subscribe(func(n *Notification) {
		if n.Type == NTBlockDisconnected && late == nil {
			late = branchBlocks(t, chain, blocks[3], 2, 2)
		}
	})
	require.NoError(t, chain.InvalidateBlock(blocks[2].Hash()))
	require.Equal(t, *blocks[1].Hash(), chain.BestSnapshot().Hash)
	require.Len(t, late, 2)
	for _, block := range late {
		assertBranchStatus(t, chain, block, true)
	}
}

// Notifications temporarily release the chain lock. An operator can
// invalidate a previously verified branch during either half of a reorg.
func TestReorganizationRespectsConcurrentInvalidation(t *testing.T) {
	for _, event := range []NotificationType{NTBlockDisconnected, NTBlockConnected} {
		t.Run(event.String(), func(t *testing.T) {
			chain, p, done := utxoCacheTestChain(t.Name())
			defer done()
			active := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 5, 1)
			side := branchBlocks(t, chain, active[0], 4, 2)
			candidate, _, err := newBlock(chain, side[3], nil)
			require.NoError(t, err)
			changed := false
			chain.Subscribe(func(n *Notification) {
				if n.Type == event && !changed {
					changed = true
					require.NoError(t, chain.InvalidateBlock(side[1].Hash()))
				}
			})
			_, _, err = chain.ProcessBlock(candidate, BFNone)
			require.True(t, changed)
			require.ErrorIs(t, err, ErrReorganizationChanged)
			require.Equal(t, *active[4].Hash(), chain.BestSnapshot().Hash)
			assertBestRecord(t, chain)
			for _, block := range append(side[1:], candidate) {
				require.False(t, chain.MainChainHasBlock(block.Hash()))
				assertBranchStatus(t, chain, block, true)
				need, err := chain.NeedsBlock(block.Hash())
				require.NoError(t, err)
				require.False(t, need)
			}
			require.NoError(t, chain.InvalidateBlock(side[1].Hash()))
			require.Equal(t, *active[4].Hash(), chain.BestSnapshot().Hash)
			assertBestRecord(t, chain)
		})
	}
}

func TestReorganizationRetryAfterConcurrentExtension(t *testing.T) {
	for _, event := range []NotificationType{NTBlockDisconnected, NTBlockConnected} {
		t.Run(event.String(), func(t *testing.T) {
			chain, p, done := utxoCacheTestChain(t.Name())
			defer done()
			active := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 5, 1)
			side := branchBlocks(t, chain, active[0], 4, 2)
			candidate, _, err := newBlock(chain, side[3], nil)
			require.NoError(t, err)
			var extension *btcutil.Block
			changed := false
			chain.Subscribe(func(n *Notification) {
				if n.Type == event && !changed {
					changed = true
					parent, err := chain.BlockByHeight(chain.BestSnapshot().Height)
					require.NoError(t, err)
					extension = branchBlocks(t, chain, parent, 1, 3)[0]
				}
			})
			_, _, err = chain.ProcessBlock(candidate, BFNone)
			require.ErrorIs(t, err, ErrReorganizationChanged)
			require.NotNil(t, extension)
			require.Equal(t, *extension.Hash(), chain.BestSnapshot().Hash)
			assertBestRecord(t, chain)
			need, err := chain.NeedsBlock(candidate.Hash())
			require.NoError(t, err)
			require.True(t, need)
			main, orphan, err := chain.ProcessBlock(candidate, BFNone)
			require.NoError(t, err)
			require.True(t, main)
			require.False(t, orphan)
			require.Equal(t, *candidate.Hash(), chain.BestSnapshot().Hash)
			require.False(t, chain.MainChainHasBlock(extension.Hash()))
			assertBestRecord(t, chain)
		})
	}
}

// A previously selected alternative can be withdrawn by an independent
// operator action while the first block of the branch is being connected.
func TestInvalidateBlockReselectsAlternative(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	active := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 7, 1)
	preferred := branchBlocks(t, chain, active[0], 5, 2)
	other := branchBlocks(t, chain, active[0], 4, 3)
	changed := false
	chain.Subscribe(func(n *Notification) {
		if !changed && n.Type == NTBlockConnected {
			changed = true
			require.Equal(t, *preferred[0].Hash(), chain.BestSnapshot().Hash)
			require.NoError(t, chain.InvalidateBlock(preferred[1].Hash()))
		}
	})
	require.NoError(t, chain.InvalidateBlock(active[1].Hash()))
	require.True(t, changed)
	require.Equal(t, *other[3].Hash(), chain.BestSnapshot().Hash)
	assertBestRecord(t, chain)
	for _, branch := range [][]*btcutil.Block{active[1:], preferred[1:]} {
		for _, block := range branch {
			assertBranchStatus(t, chain, block, true)
		}
	}
	require.NoError(t, chain.InvalidateBlock(active[1].Hash()))
	require.Equal(t, *other[3].Hash(), chain.BestSnapshot().Hash)
}

// A read failure at the common ancestor must not publish a partial detach.
// Repeating the same operation once the parent is available must work.
func TestForkPointReadRetry(t *testing.T) {
	for _, mode := range []string{"invalidate", "longer branch"} {
		t.Run(mode, func(t *testing.T) {
			chain, p, done := utxoCacheTestChain(t.Name())
			defer done()
			active := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 5, 1)
			fork := active[0]
			change := func() error { return chain.InvalidateBlock(active[1].Hash()) }
			want := fork.Hash()
			if mode == "longer branch" {
				side := branchBlocks(t, chain, fork, 4, 2)
				candidate, _, err := newBlock(chain, side[3], nil)
				require.NoError(t, err)
				want = candidate.Hash()
				change = func() error {
					_, _, err := chain.ProcessBlock(candidate, BFNone)
					return err
				}
			}

			var events []NotificationType
			chain.Subscribe(func(n *Notification) { events = append(events, n.Type) })
			db := &replayBlockDB{DB: chain.db, at: *fork.Hash()}
			chain.db = db
			err := change()
			var dbErr database.Error
			require.ErrorAs(t, err, &dbErr)
			require.Equal(t, database.ErrBlockNotFound, dbErr.ErrorCode)
			require.Empty(t, events)
			require.Equal(t, *active[4].Hash(), chain.BestSnapshot().Hash)
			assertBestRecord(t, chain)
			for _, block := range active {
				assertBranchStatus(t, chain, block, false)
			}

			if mode == "longer branch" {
				// Verification did not finish. The candidate must still
				// take the normal validation path on a cold retry.
				node := chain.index.LookupNode(want)
				require.NotNil(t, node)
				require.Equal(t, statusDataStored, chain.index.NodeStatus(node))
				require.Empty(t, chain.index.dirty)
			}

			db = &replayBlockDB{DB: db.DB}
			chain.db = db
			require.NoError(t, change())
			require.Equal(t, *want, chain.BestSnapshot().Hash)
			require.NotEmpty(t, events)
			require.Equal(t, NTBlockDisconnected, events[0])
			assertBestRecord(t, chain)
			if mode == "invalidate" {
				// Four detached blocks and one fork point, each read once.
				require.Equal(t, len(active), db.reads)
				require.Len(t, events, len(active)-1)
			}
		})
	}
}

// Fail only the block status batch. The candidate itself and the active
// chain use the normal ffldb transactions.
type statusWriteFailure struct {
	database.DB
	cause error
}

func (db statusWriteFailure) Update(fn func(database.Tx) error) error {
	return db.DB.Update(func(tx database.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		return db.cause
	})
}

type indexDecision struct {
	IndexManager
	err error
}

func (m indexDecision) ConnectBlock(database.Tx, *btcutil.Block, []SpentTxOut) error {
	return m.err
}

func TestBranchStatusWriteFailure(t *testing.T) {
	for _, mode := range []string{"extend", "fork", "reconsider"} {
		t.Run(mode, func(t *testing.T) {
			chain, p, done := utxoCacheTestChain(t.Name())
			defer done()
			active := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 4, 1)
			parent := active[3]
			if mode != "extend" {
				parent = branchBlocks(t, chain, active[0], 3, 2)[2]
			}
			next, _, err := newBlock(chain, parent, nil)
			require.NoError(t, err)
			decision := RuleError{ErrorCode: ErrMissingTxOut, Description: "test index decision"}
			if mode == "extend" {
				chain.indexManager = indexDecision{err: decision}
			} else {
				probe := &reorgProbe{DB: chain.db, stop: "+5", err: errTestIndexAbort}
				chain.db, chain.reapPrefixSource = probe, probe
				if mode == "reconsider" {
					_, _, err = chain.ProcessBlock(next, BFNone)
					require.ErrorIs(t, err, errTestIndexAbort)
				}
				probe.err = decision
			}

			cause := database.Error{ErrorCode: database.ErrCorruption, Description: "status update failed"}
			db := chain.index.db
			chain.index.db = statusWriteFailure{db, cause}
			if mode == "reconsider" {
				err = chain.ReconsiderBlock(next.Hash())
			} else {
				_, _, err = chain.ProcessBlock(next, BFNone)
			}
			require.ErrorIs(t, err, decision)
			require.ErrorIs(t, err, cause)
			require.True(t, database.IsStorageUnavailable(err))
			require.Equal(t, *active[3].Hash(), chain.BestSnapshot().Hash)
			assertBestRecord(t, chain)
			require.Equal(t, statusDataStored, diskBranchStatus(t, chain, next))

			// A repeated operator action can find the rejection already
			// in memory. It still has to make that decision durable.
			err = chain.InvalidateBlock(next.Hash())
			require.ErrorIs(t, err, cause)
			require.Equal(t, statusDataStored, diskBranchStatus(t, chain, next))
			chain.index.db = db
			require.NoError(t, chain.InvalidateBlock(next.Hash()))
			assertBranchStatus(t, chain, next, true)
			reopened, err := reloadChainIndex(chain, db)
			require.NoError(t, err)
			assertBranchStatus(t, reopened, next, true)
			require.Equal(t, *active[3].Hash(), reopened.bestChain.Tip().hash)
		})
	}
}

// A restored side branch can retain a recorded invalidation at its root
// while its descendants still carry their earlier status. Selecting a new
// tip must account for the entire ancestry and keep other branches usable.
func TestRestoredBranchSelection(t *testing.T) {
	for _, tc := range []struct {
		name    string
		root    int
		restart bool
	}{
		{"parent", 7, true},
		{"ancestor", 2, true},
		{"live parent", 7, false},
		{"live ancestor", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain, p, done := utxoCacheTestChain(t.Name())
			defer done()
			active := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 12, 1)
			long := branchBlocks(t, chain, active[0], 9, 2)
			other := branchBlocks(t, chain, active[0], 8, 3)
			root := long[tc.root]
			require.NoError(t, chain.FlushUtxoCache(FlushRequired))
			require.NoError(t, chain.InvalidateBlock(root.Hash()))
			// Restore the earlier child flags. Cover both startup and
			// discovery during live branch selection.
			for _, block := range long[tc.root+1:] {
				node := chain.index.LookupNode(block.Hash())
				require.NotZero(t, chain.index.NodeStatus(node)&statusInvalidAncestor)
				chain.index.UnsetStatusFlags(node, statusInvalidAncestor)
				chain.index.SetStatusFlags(node, statusValid)
			}
			require.NoError(t, chain.index.flushToDB())

			reload := func() *BlockChain {
				t.Helper()
				next, err := New(&Config{DB: chain.db, ChainParams: p,
					TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
				require.NoError(t, err)
				return next
			}
			if tc.restart {
				chain = reload()
				require.Equal(t, *active[11].Hash(), chain.BestSnapshot().Hash)
				for i, block := range long {
					assertBranchStatus(t, chain, block, i >= tc.root)
				}
			}
			require.NoError(t, chain.InvalidateBlock(active[1].Hash()))
			require.Equal(t, *other[7].Hash(), chain.BestSnapshot().Hash)
			assertBestRecord(t, chain)
			for i, block := range long {
				assertBranchStatus(t, chain, block, i >= tc.root)
			}
			for _, block := range other {
				assertBranchStatus(t, chain, block, false)
			}

			chain = reload()
			require.Equal(t, *other[7].Hash(), chain.BestSnapshot().Hash)
			require.NoError(t, chain.ReconsiderBlock(root.Hash()))
			require.Equal(t, *long[8].Hash(), chain.BestSnapshot().Hash)
			assertBestRecord(t, chain)
			for _, block := range long {
				assertBranchStatus(t, chain, block, false)
			}
		})
	}
}
