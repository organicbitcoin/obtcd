// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestTransactionStorageFailure(t *testing.T) {
	for _, mode := range []string{"temporary", "corruption", "requested", "alternate", "headers", "combined", "combined fatal", "interrupted"} {
		t.Run(mode, func(t *testing.T) {
			params := &chaincfg.ObtcRegTestParams
			requested := mode == "requested" || mode == "alternate" || mode == "headers" || mode == "combined" || mode == "interrupted"
			if requested {
				params = currentSyncParams()
			}
			funding := reorgSpend(wire.OutPoint{Index: 1}, 50000)
			tx := reorgSpend(wire.OutPoint{Hash: *funding.Hash()}, 40000)
			failure := errors.New("temporary UTXO read failure")
			terminal := mode == "corruption" || mode == "combined fatal"
			if terminal {
				failure = database.Error{ErrorCode: database.ErrCorruption, Description: "unreadable UTXO"}
			}
			if mode == "combined" || mode == "combined fatal" {
				if !terminal {
					failure = database.Error{ErrorCode: database.ErrDriverSpecific, Description: "temporary UTXO failure"}
				}
				failure = errors.Join(mempool.RuleError{Err: mempool.TxRuleError{Description: "duplicate"}}, failure)
			}
			if mode == "interrupted" {
				failure = errors.Join(blockchain.ErrInterruptRequested, mempool.RuleError{Err: mempool.TxRuleError{Description: "duplicate"}})
			}
			unavailable := true
			pool := mempool.New(&mempool.Config{
				ChainParams:    params,
				Policy:         mempool.Policy{AcceptNonStd: true, MaxSigOpCostPerTx: blockchain.MaxBlockSigOpsCost / 4},
				BestHeight:     func() int32 { return 1 },
				MedianTimePast: time.Now,
				FetchUtxoView: func(*btcutil.Tx) (*blockchain.UtxoViewpoint, error) {
					if unavailable {
						return nil, failure
					}
					view := blockchain.NewUtxoViewpoint()
					view.AddTxOut(funding, 0, 1)
					return view, nil
				},
				CalcSequenceLock: func(*btcutil.Tx, *blockchain.UtxoViewpoint) (*blockchain.SequenceLock, error) {
					return &blockchain.SequenceLock{Seconds: -1, BlockHeight: -1}, nil
				},
			})
			var checkpoints []chaincfg.Checkpoint
			var checkpoint *btcutil.Block
			if mode == "headers" {
				checkpoint = syncBlocks(t, params, 1)[0]
				checkpoints = []chaincfg.Checkpoint{{Height: 1, Hash: checkpoint.Hash()}}
			}
			chain := createNetsyncTestChain(t, params, checkpoints...)
			sm, err := New(&Config{Chain: chain, TxMemPool: pool, MaxPeers: 2})
			require.NoError(t, err)
			t.Cleanup(func() { _ = sm.Stop() })
			p, received := observeSyncPeer(t, params, 0, syncServices)
			sm.handleNewPeerMsg(p)
			if requested {
				item := wire.InvVect{Type: wire.InvTypeTx, Hash: *tx.Hash()}
				want := []*wire.InvVect{wire.NewInvVect(wire.InvTypeWitnessTx, tx.Hash())}
				announceInventory(t, sm, p, item)
				require.Equal(t, want, nextRequest(t, received.data).InvList)
				source, requests := p, received
				if mode == "alternate" {
					source, requests = observeSyncPeer(t, params, 0, syncServices)
					sm.handleNewPeerMsg(source)
					announceInventory(t, sm, source, item)
				}
				finish := func() {}
				if mode == "headers" {
					next, headers := observeSyncPeer(t, params, 1, syncServices)
					sm.handleNewPeerMsg(next)
					requireHeaderRequest(t, headers, params.GenesisHash, checkpoint.Hash())
					finish = func() {
						sm.handleStallSample()
						require.Empty(t, sm.requestedTxns)
						sendSyncHeaders(t, sm, next, checkpoint)
						requireBlockRequests(t, headers, checkpoint)
						sm.handleBlockMsg(&blockMsg{peer: next, block: checkpoint})
						require.Equal(t, syncByInv, sm.phase)
					}
				}
				sm.handleTxMsg(&txMsg{peer: p, tx: tx})
				require.False(t, pool.HaveTransaction(tx.Hash()))
				require.Empty(t, sm.requestedTxns)
				require.Empty(t, sm.rejectedTxns)
				if mode == "alternate" {
					sm.handleDonePeerMsg(p)
				}
				unavailable = false
				finish()
				sm.handleStallSample()
				require.Same(t, sm.peerStates[source], sm.requestedTxns[item.Hash].owner)
				require.Equal(t, want, nextRequest(t, requests.data).InvList)
				sm.handleTxMsg(&txMsg{peer: source, tx: tx})
				require.True(t, pool.IsTransactionInPool(tx.Hash()))
				require.Empty(t, sm.requestedTxns)
				require.Empty(t, sm.deferred)
				return
			}
			sm.Start()
			submit := func() {
				t.Helper()
				done := make(chan struct{}, 1)
				sm.QueueTx(tx, p, done)
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("transaction submission did not finish")
				}
			}
			submit()
			require.False(t, pool.HaveTransaction(tx.Hash()))
			if terminal {
				select {
				case <-sm.StorageFailed():
				case <-time.After(5 * time.Second):
					t.Fatal("missing storage failure notification")
				}
				require.ErrorIs(t, sm.Stop(), failure)
			} else {
				unavailable = false
				submit()
				require.True(t, pool.IsTransactionInPool(tx.Hash()))
				require.NoError(t, sm.Stop())
			}
			require.Empty(t, received.rejects)
		})
	}
}

func TestOrphanTransactionStorageFailure(t *testing.T) {
	for _, mode := range []string{
		"parent", "local", "confirmed", "already-arrived", "source-left",
		"fatal", "combined", "combined fatal", "interrupted",
		"stop", "fatal stop", "fatal flush", "fatal sample", "fatal block", "fatal idle",
		"fatal pause", "fatal queue", "transient pause",
	} {
		t.Run(mode, func(t *testing.T) {
			sm, db := inventoryLookupManager(t)
			p, received := observeSyncPeer(t, sm.chainParams, 0, syncServices)
			sm.handleNewPeerMsg(p)
			spend := func(tx *btcutil.Tx, amount int64) *btcutil.Tx {
				return reorgSpend(wire.OutPoint{Hash: *tx.Hash()}, amount)
			}
			funding := reorgSpend(wire.OutPoint{Index: 1}, 50000)
			parent := spend(funding, 40000)
			child := spend(parent, 30000)
			leaf := spend(child, 20000)
			var failure error
			confirmed := false
			pool := mempool.New(&mempool.Config{
				ChainParams:    sm.chainParams,
				Policy:         mempool.Policy{AcceptNonStd: true, MaxSigOpCostPerTx: blockchain.MaxBlockSigOpsCost / 4, MaxOrphanTxs: 3, MaxOrphanTxSize: 1000},
				BestHeight:     func() int32 { return 1 },
				MedianTimePast: time.Now,
				FetchUtxoView: func(tx *btcutil.Tx) (*blockchain.UtxoViewpoint, error) {
					if tx == child && failure != nil {
						err := failure
						failure = nil
						return nil, err
					}
					view := blockchain.NewUtxoViewpoint()
					view.Entries()[tx.MsgTx().TxIn[0].PreviousOutPoint] = nil
					view.AddTxOut(funding, 0, 1)
					if confirmed {
						view.AddTxOut(parent, 0, 1)
					}
					return view, nil
				},
				CalcSequenceLock: func(*btcutil.Tx, *blockchain.UtxoViewpoint) (*blockchain.SequenceLock, error) {
					return &blockchain.SequenceLock{Seconds: -1, BlockHeight: -1}, nil
				},
			})
			sm.txMemPool = pool
			for _, tx := range []*btcutil.Tx{leaf, child} {
				announceInventory(t, sm, p, wire.InvVect{Type: wire.InvTypeTx, Hash: *tx.Hash()})
				require.Equal(t, *tx.Hash(), nextRequest(t, received.data).InvList[0].Hash)
				sm.handleTxMsg(&txMsg{peer: p, tx: tx})
				require.True(t, pool.IsOrphanInPool(tx.Hash()))
			}
			failure = errors.New("temporary child view failure")
			if mode == "interrupted" {
				failure = errors.Join(blockchain.RuleError{ErrorCode: blockchain.ErrMissingTxOut}, blockchain.ErrInterruptRequested)
			}
			if mode == "combined" {
				failure = errors.Join(blockchain.RuleError{ErrorCode: blockchain.ErrMissingTxOut},
					database.Error{ErrorCode: database.ErrDriverSpecific, Description: "temporary child view failure"})
			}
			switch mode {
			case "confirmed":
				confirmed = true
				msg := wire.NewMsgBlock(&wire.BlockHeader{})
				require.NoError(t, msg.AddTransaction(sm.chainParams.GenesisBlock.Transactions[0]))
				require.NoError(t, msg.AddTransaction(parent.MsgTx()))
				sm.handleBlockchainNotification(&blockchain.Notification{Type: blockchain.NTBlockConnected, Data: btcutil.NewBlock(msg)})
			case "stop", "fatal stop", "fatal flush", "fatal sample", "fatal block", "fatal idle",
				"fatal pause", "fatal queue", "transient pause":
				// Local acceptance can release a child while the sync
				// handler is idle, or just as the node shuts down.
				cause := database.Error{ErrorCode: database.ErrCorruption, Description: "unreadable child UTXO"}
				if mode != "stop" && mode != "transient pause" {
					failure = cause
				}
				var resume chan<- struct{}
				switch mode {
				case "fatal idle":
					sm.Start()
					require.True(t, sm.IsCurrent())
				case "stop", "fatal stop", "fatal flush", "fatal pause", "transient pause":
					if mode == "fatal flush" {
						db.failAfterStore = sm.chainParams.GenesisHash
					}
					sm.Start()
					resume = sm.Pause()
					defer func() {
						if resume != nil {
							close(resume)
						}
					}()
				}
				accepted, err := pool.ProcessTransaction(parent, false, false, 0)
				require.NoError(t, err)
				require.Len(t, accepted, 1)
				require.NoError(t, failure)
				switch mode {
				case "fatal sample":
					sm.handleStallSample()
					require.ErrorIs(t, sm.stopErr, cause)
				case "fatal block":
					block := syncBlocks(t, sm.chainParams, 1)[0]
					orphan, connected, err := sm.processBlock(block, blockchain.BFNone)
					require.NoError(t, err)
					require.False(t, orphan)
					require.True(t, connected)
					require.ErrorIs(t, sm.stopErr, cause)
				case "fatal queue", "transient pause":
					reply := make(chan processBlockResponse, 1)
					sm.enqueue(processBlockMsg{
						block: btcutil.NewBlock(sm.chainParams.GenesisBlock.Copy()),
						reply: reply,
					})
					if mode == "fatal queue" {
						sm.Start()
					} else {
						require.Empty(t, reply)
						close(resume)
						resume = nil
					}
					select {
					case result := <-reply:
						if mode == "fatal queue" {
							require.ErrorIs(t, result.err, ErrShutdown)
						} else {
							var rule blockchain.RuleError
							require.ErrorAs(t, result.err, &rule)
							require.Equal(t, blockchain.ErrDuplicateBlock, rule.ErrorCode)
						}
					case <-time.After(5 * time.Second):
						t.Fatal("queued block was not acknowledged")
					}
				case "fatal idle", "fatal pause":
					select {
					case <-sm.StorageFailed():
					case <-time.After(5 * time.Second):
						t.Fatal("handler did not report the orphan storage failure")
					}
				}
				err = sm.Stop()
				if mode == "stop" || mode == "transient pause" {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, cause)
					require.ErrorIs(t, sm.Stop(), cause)
					if mode == "fatal flush" {
						require.ErrorContains(t, err, "flush UTXO cache")
					}
				}
				require.Empty(t, pool.TakeOrphanFailures())
				require.Empty(t, sm.deferred)
				require.Empty(t, received.rejects)
				return
			case "local":
				accepted, err := pool.ProcessTransaction(parent, false, false, 0)
				require.NoError(t, err)
				require.Len(t, accepted, 1)
			case "fatal", "combined fatal":
				cause := database.Error{ErrorCode: database.ErrCorruption, Description: "unreadable child UTXO"}
				failure = cause
				if mode == "combined fatal" {
					failure = errors.Join(cause, blockchain.RuleError{ErrorCode: blockchain.ErrMissingTxOut})
				}
				sm.Start()
				done := make(chan struct{}, 1)
				sm.QueueTx(parent, p, done)
				select {
				case <-sm.StorageFailed():
				case <-time.After(5 * time.Second):
					t.Fatal("orphan storage failure did not reach sync owner")
				}
				require.ErrorIs(t, sm.Stop(), cause)
				require.Len(t, done, 1)
				require.True(t, pool.IsTransactionInPool(parent.Hash()))
				require.Empty(t, received.rejects)
				return
			default:
				sm.handleTxMsg(&txMsg{peer: p, tx: parent})
				require.True(t, pool.IsTransactionInPool(parent.Hash()))
			}
			require.NoError(t, failure)
			require.False(t, pool.HaveTransaction(child.Hash()))
			require.True(t, pool.IsOrphanInPool(leaf.Hash()))
			switch mode {
			case "already-arrived":
				sm.handleTxMsg(&txMsg{peer: p, tx: child})
			case "source-left":
				sm.handleDonePeerMsg(p)
			}
			sm.handleStallSample()
			if mode != "already-arrived" && mode != "source-left" {
				require.Len(t, sm.requestedTxns, 1)
				require.Equal(t, []*wire.InvVect{wire.NewInvVect(wire.InvTypeWitnessTx, child.Hash())}, nextRequest(t, received.data).InvList)
				sm.handleTxMsg(&txMsg{peer: p, tx: child})
			}
			require.Equal(t, mode != "source-left", pool.IsTransactionInPool(child.Hash()))
			require.Equal(t, mode != "source-left", pool.IsTransactionInPool(leaf.Hash()))
			require.Empty(t, sm.requestedTxns)
			require.Empty(t, sm.deferred)
			require.Empty(t, sm.rejectedTxns)
			require.Empty(t, received.rejects)
		})
	}
}

// Rejection can depend on the chain tip. Blocks accepted through local
// submission must expire this cache just as downloaded blocks do.
func TestLocalBlockExpiresTransactionRejections(t *testing.T) {
	sm, _ := inventoryLookupManager(t)
	p, received := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	sm.handleNewPeerMsg(p)
	tx := reorgSpend(wire.OutPoint{Index: 1}, 50000)
	item := wire.InvVect{Type: wire.InvTypeTx, Hash: *tx.Hash()}
	sm.rejectedTxns[item.Hash] = struct{}{}
	blocks := syncBlocks(t, sm.chainParams, 2)
	sm.Start()
	orphan, err := sm.ProcessBlock(blocks[1], blockchain.BFNone)
	require.NoError(t, err)
	require.True(t, orphan)
	resume := sm.Pause()
	retained := len(sm.rejectedTxns)
	close(resume)
	require.Equal(t, 1, retained)

	orphan, err = sm.ProcessBlock(blocks[0], blockchain.BFNone)
	require.NoError(t, err)
	require.False(t, orphan)
	resume = sm.Pause()
	defer close(resume)
	require.Equal(t, *blocks[1].Hash(), sm.chain.BestSnapshot().Hash)
	require.Empty(t, sm.rejectedTxns)
	announceInventory(t, sm, p, item)
	require.Equal(t, []*wire.InvVect{wire.NewInvVect(wire.InvTypeWitnessTx, tx.Hash())},
		nextRequest(t, received.data).InvList)
}

// Operator branch changes bypass SyncManager.ProcessBlock. Exercise all
// three places where stale rejection state could suppress a transaction.
func TestOperatorBranchTransactionRetry(t *testing.T) {
	for _, mode := range []string{"announcement", "deferred", "in flight"} {
		t.Run(mode, func(t *testing.T) {
			sm, _ := inventoryLookupManager(t)
			p, received := observeSyncPeer(t, sm.chainParams, 0, syncServices)
			sm.handleNewPeerMsg(p)
			blocks := syncBlocks(t, sm.chainParams, 2)
			for _, block := range blocks {
				_, connected, err := sm.processBlock(block, blockchain.BFNone)
				require.NoError(t, err)
				require.True(t, connected)
			}
			confirmed, notify := newReorgPool(sm, func() int32 { return sm.chain.BestSnapshot().Height })
			sm.peerNotifier = &headerNotifier{notify}
			for i, change := range []func(*chainhash.Hash) error{sm.chain.InvalidateBlock, sm.chain.ReconsiderBlock} {
				funding := reorgSpend(wire.OutPoint{Index: uint32(i + 1)}, 50000)
				prev := wire.OutPoint{Hash: *funding.Hash()}
				confirmed[prev] = funding
				tx := reorgSpend(prev, 40000)
				item := wire.InvVect{Type: wire.InvTypeTx, Hash: *tx.Hash()}
				if mode == "in flight" {
					announceInventory(t, sm, p, item)
					require.Contains(t, sm.requestedTxns, item.Hash)
					require.Equal(t, item.Hash, nextRequest(t, received.data).InvList[0].Hash)
				}
				// Cache a previous verdict at this tip. Repeated offers
				// for this tip alone should remain suppressed.
				sm.rejectedTxns[item.Hash] = struct{}{}
				if mode != "in flight" {
					announceInventory(t, sm, p, item)
					require.NotContains(t, sm.requestedTxns, item.Hash)
				}
				require.NoError(t, change(blocks[1].Hash()))
				switch mode {
				case "announcement":
					announceInventory(t, sm, p, item)
				case "deferred":
					sm.deferInventory(p.ID(), wire.InvTypeTx, item.Hash)
					sm.handleStallSample()
				}
				if mode != "in flight" {
					require.Contains(t, sm.requestedTxns, item.Hash)
					require.Equal(t, item.Hash, nextRequest(t, received.data).InvList[0].Hash)
				}
				sm.handleTxMsg(&txMsg{peer: p, tx: tx})
				require.True(t, sm.txMemPool.IsTransactionInPool(tx.Hash()))
				require.Empty(t, sm.requestedTxns)
				require.Empty(t, sm.rejectedTxns)
			}
		})
	}
}

func TestDisconnectedTransactionStorageFailure(t *testing.T) {
	for _, mode := range []string{"active", "paused", "before start", "queued", "transient"} {
		t.Run(mode, func(t *testing.T) {
			params := &chaincfg.ObtcRegTestParams
			code := database.ErrCorruption
			if mode == "transient" {
				code = database.ErrDriverSpecific
			}
			failure := database.Error{ErrorCode: code, Description: "could not load disconnected input"}
			read := 0
			pool := mempool.New(&mempool.Config{
				ChainParams:    params,
				Policy:         mempool.Policy{AcceptNonStd: true, MaxSigOpCostPerTx: blockchain.MaxBlockSigOpsCost / 4},
				BestHeight:     func() int32 { return 1 },
				MedianTimePast: time.Now,
				FetchUtxoView:  func(*btcutil.Tx) (*blockchain.UtxoViewpoint, error) { read++; return nil, failure },
			})
			chain := createNetsyncTestChain(t, params)
			sm, err := New(&Config{Chain: chain, TxMemPool: pool, MaxPeers: 1})
			require.NoError(t, err)
			t.Cleanup(func() { _ = sm.Stop() })
			if mode != "before start" && mode != "queued" {
				sm.Start()
			}
			if mode == "paused" {
				defer close(sm.Pause())
			}
			// A branch change initiated outside the handler may also
			// deliver a disconnect before the handler has started.
			msg := wire.NewMsgBlock(&wire.BlockHeader{})
			require.NoError(t, msg.AddTransaction(params.GenesisBlock.Transactions[0]))
			tx := reorgSpend(wire.OutPoint{Index: 1}, 40000)
			require.NoError(t, msg.AddTransaction(tx.MsgTx()))
			notification := &blockchain.Notification{Type: blockchain.NTBlockDisconnected, Data: btcutil.NewBlock(msg)}
			sm.handleBlockchainNotification(notification)
			require.Equal(t, 1, read)
			require.True(t, pool.IsEmpty())
			switch mode {
			case "transient":
				sm.handleBlockchainNotification(notification)
				require.Equal(t, 2, read)
				require.NoError(t, sm.Stop())
				return
			case "before start":
				sm.handleBlockchainNotification(notification)
				require.Equal(t, 1, read)
			case "queued":
				// Both a block and the previous disconnect failure
				// are ready when the handler first runs. Always stop
				// before processing the queued request.
				reply := make(chan processBlockResponse, 1)
				sm.enqueue(processBlockMsg{
					block: btcutil.NewBlock(params.GenesisBlock.Copy()),
					reply: reply,
				})
				sm.Start()
				select {
				case result := <-reply:
					require.ErrorIs(t, result.err, ErrShutdown)
				case <-time.After(3 * time.Second):
					t.Fatal("queued request did not complete during shutdown")
				}
			default:
				select {
				case <-sm.StorageFailed():
				case <-time.After(3 * time.Second):
					t.Fatal("storage failure during reaccept did not reach node")
				}
			}
			require.ErrorIs(t, sm.Stop(), failure)
			require.ErrorContains(t, sm.Stop(), tx.Hash().String())
			require.Equal(t, 1, read)
		})
	}
}

func prepareSpendFork(t *testing.T, chain *blockchain.BlockChain, params *chaincfg.Params) ([]*btcutil.Block, *btcutil.Tx) {
	t.Helper()
	// Fork after height 1. Only the original branch spends its reward.
	blocks := syncBlocks(t, params, 4)
	reward := blocks[0].Transactions()[0]
	op := wire.OutPoint{Hash: *reward.Hash()}
	spend := reorgSpend(op, reward.MsgTx().TxOut[0].Value-10_000)
	alternate := blocks[1].MsgBlock().Copy()
	coinbase := alternate.Transactions[0]
	coinbase.TxIn[0].SignatureScript = append(coinbase.TxIn[0].SignatureScript, 1, 1)
	require.NoError(t, alternate.AddTransaction(spend.MsgTx()))
	alternate.Header.MerkleRoot = blockchain.CalcMerkleRoot(
		[]*btcutil.Tx{btcutil.NewTx(coinbase), spend}, false,
	)
	target := blockchain.CompactToBig(params.PowLimitBits)
	for {
		hash := alternate.BlockHash()
		if blockchain.HashToBig(&hash).Cmp(target) <= 0 {
			break
		}
		alternate.Header.Nonce++
	}
	old := btcutil.NewBlock(alternate)
	for _, block := range []*btcutil.Block{blocks[0], old, blocks[1]} {
		_, orphan, err := chain.ProcessBlock(block, blockchain.BFNone)
		require.NoError(t, err)
		require.False(t, orphan)
	}
	require.Equal(t, *old.Hash(), chain.BestSnapshot().Hash)
	return blocks, spend
}

// The second branch first wins at height 3. Its arrival disconnects
// a spend on the old branch, synchronously inside ProcessBlock.
func TestBlockReorgStorageReply(t *testing.T) {
	for _, tc := range []struct {
		name       string
		code       database.ErrorCode
		wantHeight int
	}{
		{"temporary", database.ErrDriverSpecific, 4},
		{"terminal", database.ErrCorruption, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := chaincfg.RegressionNetParams
			params.CoinbaseMaturity = 1
			path := filepath.Join(t.TempDir(), "db")
			db, err := database.Create("ffldb", path, params.Net)
			require.NoError(t, err)
			t.Cleanup(func() {
				if db != nil {
					require.NoError(t, db.Close())
				}
			})
			chain := testChainWithDB(t, db, &params)
			blocks, spend := prepareSpendFork(t, chain, &params)

			failure := database.Error{ErrorCode: tc.code, Description: "disconnected input lookup"}
			reads := 0
			pool := mempool.New(&mempool.Config{
				ChainParams:    &params,
				Policy:         mempool.Policy{AcceptNonStd: true, MaxSigOpCostPerTx: blockchain.MaxBlockSigOpsCost / 4},
				BestHeight:     func() int32 { return chain.BestSnapshot().Height },
				MedianTimePast: time.Now,
				FetchUtxoView: func(tx *btcutil.Tx) (*blockchain.UtxoViewpoint, error) {
					if *tx.Hash() == *spend.Hash() {
						reads++
						return nil, failure
					}
					return chain.FetchUtxoView(tx)
				},
			})
			sm, err := New(&Config{Chain: chain, TxMemPool: pool, MaxPeers: 1})
			require.NoError(t, err)
			t.Cleanup(func() { _ = sm.Stop() })

			// Both requests must be waiting when the winning block
			// triggers the failed lookup in its disconnect callback.
			require.GreaterOrEqual(t, cap(sm.msgChan), 2)
			enqueue := func(block *btcutil.Block) chan processBlockResponse {
				ch := make(chan processBlockResponse, 1)
				sm.enqueue(processBlockMsg{block: block, reply: ch})
				return ch
			}
			wait := func(ch <-chan processBlockResponse) processBlockResponse {
				t.Helper()
				select {
				case result := <-ch:
					return result
				case <-time.After(5 * time.Second):
					t.Fatal("request did not finish")
				}
				return processBlockResponse{}
			}
			winning := enqueue(blocks[2])
			queued := enqueue(blocks[3])
			sm.Start()
			result := wait(winning)
			require.NoError(t, result.err)
			require.False(t, result.isOrphan)
			second := wait(queued)
			if tc.code == database.ErrCorruption {
				require.ErrorIs(t, second.err, ErrShutdown)
				require.ErrorIs(t, sm.Stop(), failure)
				require.ErrorContains(t, sm.Stop(), spend.Hash().String())
			} else {
				require.NoError(t, second.err)
				require.False(t, second.isOrphan)
				require.NoError(t, sm.Stop())
			}
			require.Equal(t, 1, reads)
			want := blocks[tc.wantHeight-1]
			require.Equal(t, *want.Hash(), chain.BestSnapshot().Hash)

			// Confirm the checkpoint and restored input after a cold reopen.
			require.NoError(t, db.Close())
			db, err = database.Open("ffldb", path, params.Net)
			require.NoError(t, err)
			snap, err := blockchain.BestSnapshotFromDB(db)
			require.NoError(t, err)
			require.Equal(t, want.Hash(), snap.UTXOStateHash)
			fresh := testChainWithDB(t, db, &params)
			require.Equal(t, *want.Hash(), fresh.BestSnapshot().Hash)
			entry, err := fresh.FetchUtxoEntry(spend.MsgTx().TxIn[0].PreviousOutPoint)
			require.NoError(t, err)
			require.NotNil(t, entry)
			require.False(t, entry.IsSpent())
		})
	}
}
