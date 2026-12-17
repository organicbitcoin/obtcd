package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type reorgNotifier struct {
	PeerNotifier
	confirmed, announced int
}

func (n *reorgNotifier) TransactionConfirmed(*btcutil.Tx)              { n.confirmed++ }
func (n *reorgNotifier) AnnounceNewTransactions(txs []*mempool.TxDesc) { n.announced += len(txs) }

func newReorgPool(sm *SyncManager, bestHeight func() int32) (map[wire.OutPoint]*btcutil.Tx, *reorgNotifier) {
	notifier := &reorgNotifier{}
	sm.peerNotifier = notifier
	confirmed := make(map[wire.OutPoint]*btcutil.Tx)
	sm.txMemPool = mempool.New(&mempool.Config{
		ChainParams:    sm.chainParams,
		Policy:         mempool.Policy{AcceptNonStd: true, MaxSigOpCostPerTx: blockchain.MaxBlockSigOpsCost / 4, MaxOrphanTxs: 5, MaxOrphanTxSize: 1000},
		BestHeight:     bestHeight,
		FeeEstimator:   sm.feeEstimator,
		MedianTimePast: time.Now,
		FetchUtxoView: func(tx *btcutil.Tx) (*blockchain.UtxoViewpoint, error) {
			view := blockchain.NewUtxoViewpoint()
			for _, in := range tx.MsgTx().TxIn {
				op := in.PreviousOutPoint
				if prev := confirmed[op]; prev != nil {
					view.AddTxOut(prev, op.Index, 1)
				} else {
					view.Entries()[op] = nil
				}
			}
			return view, nil
		},
		CalcSequenceLock: func(*btcutil.Tx, *blockchain.UtxoViewpoint) (*blockchain.SequenceLock, error) {
			return &blockchain.SequenceLock{Seconds: -1, BlockHeight: -1}, nil
		},
	})
	return confirmed, notifier
}

func reorgSpend(op wire.OutPoint, value int64) *btcutil.Tx {
	tx := wire.NewMsgTx(1)
	tx.AddTxIn(wire.NewTxIn(&op, nil, nil))
	tx.AddTxOut(wire.NewTxOut(value, []byte{txscript.OP_TRUE}))
	tx.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))
	return btcutil.NewTx(tx)
}

// Use a real transaction pool with a controllable set of confirmed inputs.
// The test chain remains at its old genesis block throughout catch-up.
func TestCatchUpMempoolNotifications(t *testing.T) {
	sm := newTestSyncManager(t, &chaincfg.ObtcRegTestParams)
	require.False(t, sm.current())
	confirmed, notifier := newReorgPool(sm, func() int32 { return 3 })
	pool := sm.txMemPool
	output := func(tx *btcutil.Tx) wire.OutPoint { return wire.OutPoint{Hash: *tx.Hash()} }
	notify := func(kind blockchain.NotificationType, tx *btcutil.Tx) {
		block := wire.NewMsgBlock(&wire.BlockHeader{})
		require.NoError(t, block.AddTransaction(sm.chainParams.GenesisBlock.Transactions[0]))
		require.NoError(t, block.AddTransaction(tx.MsgTx()))
		sm.handleBlockchainNotification(&blockchain.Notification{Type: kind, Data: btcutil.NewBlock(block)})
	}
	funding := reorgSpend(wire.OutPoint{Index: 1}, 50_000)
	parent := reorgSpend(output(funding), 40_000)
	child := reorgSpend(output(parent), 30_000)
	confirmed[output(funding)] = funding
	notify(blockchain.NTBlockDisconnected, parent)
	require.True(t, pool.IsTransactionInPool(parent.Hash()))
	_, err := pool.ProcessTransaction(child, false, false, 0)
	require.NoError(t, err)

	// Reconnecting during catch-up must remove the confirmed parent,
	// while its valid unconfirmed child remains in the pool.
	delete(confirmed, output(funding))
	confirmed[output(parent)] = parent
	notify(blockchain.NTBlockConnected, parent)
	require.False(t, pool.HaveTransaction(parent.Hash()))
	require.True(t, pool.IsTransactionInPool(child.Hash()))
	require.Equal(t, 1, notifier.confirmed)
	delete(confirmed, output(parent))
	notify(blockchain.NTBlockDisconnected, parent)
	require.False(t, pool.HaveTransaction(child.Hash()), "missing input leaves no accepted parent")

	// An orphan-only pool must also be considered during catch-up.
	_, err = pool.ProcessTransaction(child, true, false, 0)
	require.NoError(t, err)
	require.True(t, pool.IsOrphanInPool(child.Hash()))
	confirmed[output(parent)] = parent
	notify(blockchain.NTBlockConnected, parent)
	require.True(t, pool.IsTransactionInPool(child.Hash()))
	require.Zero(t, notifier.announced)

	// A replacement on the active chain also removes its conflicting
	// transaction and all dependent transactions from the main pool.
	grandchild := reorgSpend(output(child), 20_000)
	_, err = pool.ProcessTransaction(grandchild, false, false, 0)
	require.NoError(t, err)
	conflict := reorgSpend(output(parent), 25_000)
	delete(confirmed, output(parent))
	confirmed[output(conflict)] = conflict
	notify(blockchain.NTBlockConnected, conflict)
	require.True(t, pool.IsEmpty())
	require.Equal(t, 3, notifier.confirmed)
	notify(blockchain.NTBlockConnected, grandchild)
	require.Equal(t, 3, notifier.confirmed, "empty pool skips catch-up processing")
}

// A newly eligible child enters the real pool while processing the parent
// block. Confirming it in the next block must provide a one-block sample,
// including at the boundary of a new fee observation window.
func TestPromotedOrphanFeeWindow(t *testing.T) {
	for _, mode := range []string{"startup", "steady", "catchup", "deep rollback"} {
		t.Run(mode, func(t *testing.T) {
			params := chaincfg.ObtcRegTestParams
			genesis := *params.GenesisBlock
			genesis.Header.Timestamp = time.Now().Truncate(time.Second)
			hash := genesis.BlockHash()
			params.GenesisBlock, params.GenesisHash = &genesis, &hash
			sm := newTestSyncManager(t, &params)
			require.True(t, sm.current())
			shared := mempool.NewFeeEstimator(0, 2)
			sm.feeEstimator = shared
			var height int32
			confirmed, notifier := newReorgPool(sm, func() int32 { return height })
			pool := sm.txMemPool

			connect := func(txs ...*btcutil.Tx) *btcutil.Block {
				t.Helper()
				height++
				msg := wire.NewMsgBlock(&wire.BlockHeader{Nonce: uint32(height)})
				require.NoError(t, msg.AddTransaction(genesis.Transactions[0]))
				for _, tx := range txs {
					require.NoError(t, msg.AddTransaction(tx.MsgTx()))
					delete(confirmed, tx.MsgTx().TxIn[0].PreviousOutPoint)
					confirmed[wire.OutPoint{Hash: *tx.Hash()}] = tx
				}
				block := btcutil.NewBlock(msg)
				block.SetHeight(height)
				sm.handleBlockchainNotification(&blockchain.Notification{
					Type: blockchain.NTBlockConnected, Data: block,
				})
				return block
			}
			if mode != "startup" {
				seed := connect()
				require.Equal(t, height, shared.LastKnownHeight())
				if mode == "deep rollback" {
					height--
					sm.handleBlockchainNotification(&blockchain.Notification{
						Type: blockchain.NTBlockDisconnected, Data: seed,
					})
					require.Equal(t, int32(mining.UnminedHeight), shared.LastKnownHeight())
				}
			}

			queuePair := func(index uint32) (*btcutil.Tx, *btcutil.Tx) {
				t.Helper()
				parent := reorgSpend(wire.OutPoint{Index: index}, 40_000)
				child := reorgSpend(wire.OutPoint{Hash: *parent.Hash()}, 30_000)
				added, err := pool.ProcessTransaction(child, true, false, 0)
				require.NoError(t, err)
				require.Empty(t, added)
				require.True(t, pool.IsOrphanInPool(child.Hash()))
				return parent, child
			}

			if mode == "catchup" {
				// A peer ahead of the local best height suppresses both
				// announcements and sampling, but the pool still advances.
				ahead := peer.NewInboundPeer(newPeerConfig(&params, wire.SFNodeNetwork, 0))
				ahead.UpdateLastBlockHeight(sm.chain.BestSnapshot().Height + 1)
				sm.syncPeer.Store(ahead)
				require.False(t, sm.current())
				parent, child := queuePair(1)
				connect(parent)
				require.True(t, pool.IsTransactionInPool(child.Hash()))
				connect(child)
				require.True(t, pool.IsEmpty())
				require.Zero(t, notifier.announced)
				require.Equal(t, int32(1), shared.LastKnownHeight())
				synced := peer.NewInboundPeer(newPeerConfig(&params, wire.SFNodeNetwork, 0))
				sm.syncPeer.Store(synced)
				require.Equal(t, sm.chain.BestSnapshot().Height, synced.LastBlock())
				require.True(t, sm.current())
			}

			parent, child := queuePair(2)
			connect(parent)
			require.Same(t, shared, sm.feeEstimator)
			require.Equal(t, height, shared.LastKnownHeight())
			require.True(t, pool.IsTransactionInPool(child.Hash()))
			require.Equal(t, 1, notifier.announced)
			if mode != "steady" {
				_, err := shared.EstimateFee(1)
				require.Error(t, err, "only the first block of the new window was sampled")
			}
			connect(child)
			require.True(t, pool.IsEmpty())
			require.Equal(t, height, shared.LastKnownHeight())
			rate, err := shared.EstimateFee(1)
			require.NoError(t, err)
			want := mempool.NewSatoshiPerByte(10_000, uint32(mempool.GetTxVirtualSize(child)))
			require.Equal(t, want.ToBtcPerKb(), rate)
			restored, err := mempool.RestoreFeeEstimator(shared.Save())
			require.NoError(t, err)
			saved, err := restored.EstimateFee(1)
			require.NoError(t, err)
			require.Equal(t, rate, saved)
		})
	}
}
