package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/mempool"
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

// Use a real transaction pool with a controllable set of confirmed inputs.
// The test chain remains at its old genesis block throughout catch-up.
func TestCatchUpMempoolNotifications(t *testing.T) {
	sm := newTestSyncManager(t, &chaincfg.ObtcRegTestParams)
	require.False(t, sm.current())
	notifier := &reorgNotifier{}
	sm.peerNotifier = notifier
	confirmed := make(map[wire.OutPoint]*btcutil.Tx)
	sm.txMemPool = mempool.New(&mempool.Config{
		ChainParams:    sm.chainParams,
		Policy:         mempool.Policy{AcceptNonStd: true, MaxSigOpCostPerTx: blockchain.MaxBlockSigOpsCost / 4, MaxOrphanTxs: 5, MaxOrphanTxSize: 1000},
		BestHeight:     func() int32 { return 3 },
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
	pool := sm.txMemPool
	output := func(tx *btcutil.Tx) wire.OutPoint { return wire.OutPoint{Hash: *tx.Hash()} }
	spend := func(op wire.OutPoint, value int64) *btcutil.Tx {
		tx := wire.NewMsgTx(1)
		tx.AddTxIn(wire.NewTxIn(&op, nil, nil))
		tx.AddTxOut(wire.NewTxOut(value, []byte{txscript.OP_TRUE}))
		tx.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))
		return btcutil.NewTx(tx)
	}
	notify := func(kind blockchain.NotificationType, tx *btcutil.Tx) {
		block := wire.NewMsgBlock(&wire.BlockHeader{})
		require.NoError(t, block.AddTransaction(sm.chainParams.GenesisBlock.Transactions[0]))
		require.NoError(t, block.AddTransaction(tx.MsgTx()))
		sm.handleBlockchainNotification(&blockchain.Notification{Type: kind, Data: btcutil.NewBlock(block)})
	}
	funding := spend(wire.OutPoint{Index: 1}, 50_000)
	parent := spend(output(funding), 40_000)
	child := spend(output(parent), 30_000)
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
	grandchild := spend(output(child), 20_000)
	_, err = pool.ProcessTransaction(grandchild, false, false, 0)
	require.NoError(t, err)
	conflict := spend(output(parent), 25_000)
	delete(confirmed, output(parent))
	confirmed[output(conflict)] = conflict
	notify(blockchain.NTBlockConnected, conflict)
	require.True(t, pool.IsEmpty())
	require.Equal(t, 3, notifier.confirmed)
	notify(blockchain.NTBlockConnected, grandchild)
	require.Equal(t, 3, notifier.confirmed, "empty pool skips catch-up processing")
}
