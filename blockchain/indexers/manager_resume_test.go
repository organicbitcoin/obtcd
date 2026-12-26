// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/internal/testhelper"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Store each indexed block once. Repeating an already committed height
// during catch-up must fail even if the manager later corrects the tip.
type resumeIndex struct {
	name      string
	hook      func(string) error
	interrupt <-chan struct{}
}

func (i *resumeIndex) Name() string                      { return i.name }
func (i *resumeIndex) Key() []byte                       { return []byte(i.name) }
func (i *resumeIndex) SetInterrupt(stop <-chan struct{}) { i.interrupt = stop }
func (i *resumeIndex) Create(tx database.Tx) error {
	if _, err := tx.Metadata().CreateBucket(i.Key()); err != nil {
		return err
	}
	return i.hook(i.name + " create")
}
func (i *resumeIndex) Init() error { return i.hook(i.name + " init") }
func (i *resumeIndex) ConnectBlock(tx database.Tx, block *btcutil.Block, _ []blockchain.SpentTxOut) error {
	b := tx.Metadata().Bucket(i.Key())
	if b.Get(block.Hash()[:]) != nil {
		return errors.New("already indexed")
	}
	if err := b.Put(block.Hash()[:], []byte{1}); err != nil {
		return err
	}
	return i.hook(fmt.Sprintf("%s add %d", i.name, block.Height()))
}
func (i *resumeIndex) DisconnectBlock(tx database.Tx, block *btcutil.Block, _ []blockchain.SpentTxOut) error {
	if err := tx.Metadata().Bucket(i.Key()).Delete(block.Hash()[:]); err != nil {
		return err
	}
	return i.hook(fmt.Sprintf("%s remove %d", i.name, block.Height()))
}

func indexResumeChain(t *testing.T, height int32) (database.DB, *blockchain.BlockChain) {
	t.Helper()
	return indexResumeChainWithScript(t, height, nil)
}

func indexResumeChainWithScript(t *testing.T, height int32, script []byte) (database.DB, *blockchain.BlockChain) {
	t.Helper()
	params := chaincfg.RegressionNetParams
	db := createIndexersTestDB(t, &params)
	chain, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: &params, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 1 << 20,
	})
	require.NoError(t, err)
	for h := int32(1); h <= height; h++ {
		cb := testhelper.CreateCoinbaseTx(h, blockchain.CalcBlockSubsidy(h, &params))
		if script != nil {
			cb.TxOut[0].PkScript = script
		}
		header := wire.BlockHeader{
			Version: 1, PrevBlock: chain.BestSnapshot().Hash, MerkleRoot: cb.TxHash(),
			Bits: params.PowLimitBits, Timestamp: time.Unix(time.Now().Unix()+int64(h), 0),
		}
		require.True(t, testhelper.SolveBlock(&header))
		block := btcutil.NewBlock(&wire.MsgBlock{Header: header, Transactions: []*wire.MsgTx{cb}})
		main, orphan, err := chain.ProcessBlock(block, blockchain.BFNone)
		require.NoError(t, err)
		require.True(t, main && !orphan)
	}
	return db, chain
}

func TestManagerInitResume(t *testing.T) {
	const notCreated = -2
	failure := errors.New("index write failed")
	for _, tc := range []struct {
		stop           string
		fail, caughtUp bool
		wantA, wantB   int32
	}{
		{"a create", false, false, notCreated, notCreated},
		{"b create", true, false, notCreated, notCreated},
		{"a init", false, false, -1, -1},
		{"b init", true, false, -1, -1},
		{"a init", false, true, 3, 3},
		{"b init", false, true, 3, 3},
		{"a add 0", false, false, 0, -1},
		{"a add 2", false, false, 2, 1},
		{"b add 2", true, false, 2, 1},
		{"b add 3", false, false, 3, 3},
	} {
		name := tc.stop
		if tc.caughtUp {
			name += " caught up"
		}
		t.Run(name, func(t *testing.T) {
			db, chain := indexResumeChain(t, 3)
			stop := make(chan struct{})
			armed := false
			var events []string
			hook := func(event string) error {
				events = append(events, event)
				if armed && event == tc.stop {
					if tc.fail {
						return failure
					}
					close(stop)
				}
				return nil
			}
			a, b := &resumeIndex{name: "a", hook: hook}, &resumeIndex{name: "b", hook: hook}
			manager := NewManager(db, []Indexer{a, b})
			if tc.caughtUp {
				require.NoError(t, manager.Init(chain, nil))
				events = nil
			}
			armed = true
			err := manager.Init(chain, stop)
			wantErr := errInterruptRequested
			if tc.fail {
				wantErr = failure
			}
			require.ErrorIs(t, err, wantErr)
			require.NotEmpty(t, events)
			require.Equal(t, tc.stop, events[len(events)-1], "callbacks after stop: %v", events)

			check := func(idx Indexer, height int32) {
				t.Helper()
				if height == notCreated {
					require.NoError(t, db.View(func(tx database.Tx) error {
						require.Nil(t, tx.Metadata().Bucket(indexTipsBucketName))
						require.Nil(t, tx.Metadata().Bucket(idx.Key()))
						return nil
					}))
					return
				}
				hash := &chainhash.Hash{}
				if height >= 0 {
					var err error
					hash, err = chain.BlockHashByHeight(height)
					require.NoError(t, err)
				}
				assertIndexerTip(t, db, idx, hash, height)
			}
			check(a, tc.wantA)
			check(b, tc.wantB)
			armed = false
			require.NoError(t, manager.Init(chain, nil))
			require.Nil(t, a.interrupt)
			require.Nil(t, b.interrupt)
			check(a, 3)
			check(b, 3)
			events = nil
			require.NoError(t, manager.Init(chain, nil))
			require.Equal(t, []string{"a init", "b init"}, events)
		})
	}
}

func TestManagerSetsInterruptBeforeCreation(t *testing.T) {
	db, chain := indexResumeChain(t, 1)
	idx := &resumeIndex{name: "expiry"}
	manager := NewManager(db, []Indexer{idx})
	var attempts int
	for range 2 {
		stop := make(chan struct{})
		idx.hook = func(event string) error {
			if event == "expiry create" {
				attempts++
				require.Equal(t, (<-chan struct{})(stop), idx.interrupt)
				if attempts == 1 {
					close(stop)
				}
			}
			return nil
		}
		err := manager.Init(chain, stop)
		if attempts == 1 {
			require.ErrorIs(t, err, errInterruptRequested)
		} else {
			require.NoError(t, err)
		}
	}
	require.Equal(t, 2, attempts)
}

func TestManagerIndexSnapshot(t *testing.T) {
	db, chain := indexResumeChain(t, 0)
	var events []string
	hook := func(s string) error { events = append(events, s); return nil }
	indexes := []Indexer{&resumeIndex{name: "first", hook: hook}}
	manager := NewManager(db, indexes)
	indexes[0] = &resumeIndex{name: "next", hook: hook}
	require.NoError(t, manager.Init(chain, nil))
	require.Equal(t, []string{"first create", "first init", "first add 0"}, events)
}

func TestManagerTipErrorChain(t *testing.T) {
	db, chain := indexResumeChain(t, 0)
	manager := NewManager(db, nil)
	failure := errors.New("source offline")
	idx := &testTipSourceIndexer{err: failure}
	require.ErrorIs(t, manager.syncIndexerTip(chain, idx, nil), failure)
	idx.err = nil
	idx.hash = &chainhash.Hash{9}
	var dbErr database.Error
	require.ErrorAs(t, manager.syncIndexerTip(chain, idx, nil), &dbErr)
	require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
}

// A disabled index still points to a branch that has since been detached.
// Reject a misplaced tip before removing any rows from that branch.
func TestManagerInactiveTipAlignment(t *testing.T) {
	db, chain := indexResumeChain(t, 3)
	var events []string
	idx := &resumeIndex{name: "a", hook: func(s string) error { events = append(events, s); return nil }}
	manager := NewManager(db, []Indexer{idx})
	require.NoError(t, manager.Init(chain, nil))
	two, err := chain.BlockHashByHeight(2)
	require.NoError(t, err)
	tip := chain.BestSnapshot().Hash
	require.NoError(t, chain.InvalidateBlock(two))
	require.Equal(t, int32(1), chain.BestSnapshot().Height)
	for _, height := range []int32{4, 2, 0} {
		require.NoError(t, db.Update(func(tx database.Tx) error {
			return dbPutIndexerTip(tx, idx.Key(), &tip, height)
		}))
		events = nil
		var bad database.Error
		require.ErrorAs(t, manager.Init(chain, nil), &bad)
		require.Equal(t, database.ErrCorruption, bad.ErrorCode)
		require.Equal(t, []string{"a init"}, events)
		assertIndexerTip(t, db, idx, &tip, height)
		require.NoError(t, db.View(func(tx database.Tx) error {
			bucket := tx.Metadata().Bucket(idx.Key())
			require.NotNil(t, bucket.Get(two[:]))
			require.NotNil(t, bucket.Get(tip[:]))
			return nil
		}))
	}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return dbPutIndexerTip(tx, idx.Key(), &tip, 3)
	}))
	require.NoError(t, manager.Init(chain, nil))
	assertIndexerTip(t, db, idx, &chain.BestSnapshot().Hash, 1)
}

func TestManagerOfflineResume(t *testing.T) {
	db, chain := indexResumeChain(t, 3)
	stop := make(chan struct{})
	var events []string
	hook := func(s string) error {
		events = append(events, s)
		if s == "b remove 3" {
			close(stop)
		}
		return nil
	}
	a, b := &resumeIndex{name: "a", hook: hook}, &resumeIndex{name: "b", hook: hook}
	manager := NewManager(db, []Indexer{a, b})
	require.NoError(t, manager.Init(chain, nil))
	two, err := chain.BlockHashByHeight(2)
	require.NoError(t, err)
	three := chain.BestSnapshot().Hash
	require.NoError(t, chain.InvalidateBlock(two))
	events = nil
	require.ErrorIs(t, manager.Init(chain, stop), errInterruptRequested)
	require.Equal(t, []string{"a init", "b init", "b remove 3"}, events)
	assertIndexerTip(t, db, a, &three, 3)
	assertIndexerTip(t, db, b, two, 2)
	events = nil
	require.NoError(t, manager.Init(chain, nil))
	require.Equal(t, []string{"a init", "b init", "b remove 2", "a remove 3", "a remove 2"}, events)
	for _, idx := range []Indexer{a, b} {
		assertIndexerTip(t, db, idx, &chain.BestSnapshot().Hash, 1)
	}
	require.NoError(t, chain.ReconsiderBlock(two))
	events = nil
	require.NoError(t, manager.Init(chain, nil))
	require.Equal(t, []string{"a init", "b init", "a add 2", "b add 2", "a add 3", "b add 3"}, events)
	for _, idx := range []Indexer{a, b} {
		assertIndexerTip(t, db, idx, &three, 3)
	}
}

// The index can report a tip from its own rebuild. CheckIndexTip reads
// that index's private rows in the same transaction as the manager write.
type checkedResumeIndex struct {
	*resumeIndex
	source *btcutil.Block
	check  func(database.Tx, chainhash.Hash, int32) error
}

func (i *checkedResumeIndex) IndexTip() (*chainhash.Hash, int32, error) {
	return i.source.Hash(), i.source.Height(), nil
}
func (i *checkedResumeIndex) CheckIndexTip(tx database.Tx, hash chainhash.Hash, height int32) error {
	return i.check(tx, hash, height)
}

func TestManagerCommitTip(t *testing.T) {
	db, chain := indexResumeChain(t, 1)
	genesis, err := chain.BlockByHeight(0)
	require.NoError(t, err)
	child, err := chain.BlockByHeight(1)
	require.NoError(t, err)
	failure := errors.New("private tip unavailable")
	idx := &checkedResumeIndex{resumeIndex: &resumeIndex{name: "private", hook: func(string) error { return nil }}, source: genesis}
	manager := NewManager(db, []Indexer{idx})
	reject := genesis
	idx.check = func(tx database.Tx, h chainhash.Hash, height int32) error {
		present := tx.Metadata().Bucket(idx.Key()).Get(child.Hash()[:]) != nil
		if present {
			require.Equal(t, *child.Hash(), h)
			require.Equal(t, int32(1), height)
		} else {
			require.Equal(t, *genesis.Hash(), h)
			require.Zero(t, height)
		}
		if reject != nil && *reject.Hash() == h {
			return failure
		}
		return nil
	}
	require.ErrorIs(t, manager.Init(chain, nil), failure)
	assertIndexerTip(t, db, idx, &chainhash.Hash{}, -1)
	reject = child
	require.ErrorIs(t, manager.Init(chain, nil), failure)
	assertIndexerTip(t, db, idx, genesis.Hash(), 0)
	reject = nil
	require.NoError(t, manager.Init(chain, nil))
	assertIndexerTip(t, db, idx, child.Hash(), 1)
	undo := func(tx database.Tx) error { return manager.DisconnectBlock(tx, child, nil) }
	// Neither a failure to verify the current tip nor a failure to
	// verify the prospective parent may remove the child's index row.
	reject = child
	require.ErrorIs(t, db.Update(undo), failure)
	assertIndexerTip(t, db, idx, child.Hash(), 1)
	reject = genesis
	require.ErrorIs(t, db.Update(undo), failure)
	assertIndexerTip(t, db, idx, child.Hash(), 1)
	reject = nil
	require.NoError(t, db.Update(undo))
	assertIndexerTip(t, db, idx, genesis.Hash(), 0)
}

// Simulate shutdown while the index manager is waiting for a writer.
// The previous completed block may be retained, but do not start a new one.
type stopIndexWriter struct {
	database.DB
	stop      chan struct{}
	remaining int
}

func (db *stopIndexWriter) Update(fn func(database.Tx) error) error {
	return db.DB.Update(func(tx database.Tx) error {
		db.remaining--
		if db.remaining == 0 {
			close(db.stop)
		}
		return fn(tx)
	})
}

func TestManagerShutdownWhileWaitingForWriter(t *testing.T) {
	for _, stage := range []string{"create", "rebuild", "catch up", "undo"} {
		t.Run(stage, func(t *testing.T) {
			db, chain := indexResumeChain(t, 2)
			var events []string
			idx := &resumeIndex{name: "a", hook: func(event string) error { events = append(events, event); return nil }}
			writer := &stopIndexWriter{DB: db, stop: make(chan struct{}), remaining: 2}
			var index Indexer = idx
			expected := []string{"a init"}
			want := &chainhash.Hash{}
			height := int32(-1)
			switch stage {
			case "create":
				writer.remaining = 1
				expected = nil
			case "rebuild":
				index = &testTipSourceIndexer{hash: &chain.BestSnapshot().Hash, height: 2}
				expected = nil
				initIndexesAtTip(t, db, want, height, index)
			case "catch up":
				initIndexesAtTip(t, db, want, height, index)
			case "undo":
				require.NoError(t, NewManager(db, []Indexer{idx}).Init(chain, nil))
				want = &chain.BestSnapshot().Hash
				height = 2
				require.NoError(t, chain.InvalidateBlock(want))
			}
			events = nil
			manager := NewManager(writer, []Indexer{index})
			require.ErrorIs(t, manager.Init(chain, writer.stop), errInterruptRequested)
			require.Equal(t, expected, events)
			if stage == "create" {
				require.NoError(t, db.View(func(tx database.Tx) error {
					require.Nil(t, tx.Metadata().Bucket(idx.Key()))
					return nil
				}))
			} else {
				assertIndexerTip(t, db, index, want, height)
			}
			require.NoError(t, manager.Init(chain, nil))
			tip := chain.BestSnapshot()
			assertIndexerTip(t, db, index, &tip.Hash, tip.Height)
		})
	}
}
