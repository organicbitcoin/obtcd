package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestSharedFeeEstimatorRecovery(t *testing.T) {
	params := chaincfg.SimNetParams
	genesis := *params.GenesisBlock
	genesis.Header.Timestamp = time.Now().Truncate(time.Second)
	hash := genesis.BlockHash()
	params.GenesisBlock = &genesis
	params.GenesisHash = &hash
	sm := newTestSyncManager(t, &params)
	require.True(t, sm.current())
	// The server, RPC and mempool all hold a reference to this object.
	shared := mempool.NewFeeEstimator(1, 2)
	sm.feeEstimator = shared
	makeBlock := func(height int32) *btcutil.Block {
		b := btcutil.NewBlock(&wire.MsgBlock{
			Header:       wire.BlockHeader{Nonce: uint32(height)},
			Transactions: []*wire.MsgTx{wire.NewMsgTx(height)},
		})
		b.SetHeight(height)
		return b
	}
	notify := func(kind blockchain.NotificationType, block *btcutil.Block) {
		sm.handleBlockchainNotification(&blockchain.Notification{Type: kind, Data: block})
	}
	notify(blockchain.NTBlockConnected, makeBlock(1))
	notify(blockchain.NTBlockConnected, makeBlock(2))
	// A disconnected block above the sampled tip was never registered.
	notify(blockchain.NTBlockDisconnected, makeBlock(4))
	require.Equal(t, int32(2), shared.LastKnownHeight())
	// Heights 3 through 6 were skipped while the chain was behind.
	seven, eight := makeBlock(7), makeBlock(8)
	notify(blockchain.NTBlockConnected, seven)
	require.Equal(t, int32(7), shared.LastKnownHeight())
	require.Same(t, shared, sm.feeEstimator)
	_, err := shared.EstimateFee(1)
	require.Error(t, err, "must collect two fresh blocks")
	shared.ObserveTransaction(&mempool.TxDesc{TxDesc: mining.TxDesc{
		Tx: eight.Transactions()[0], Height: 7, Fee: 1000,
	}})
	notify(blockchain.NTBlockConnected, eight)
	rate, err := shared.EstimateFee(1)
	require.NoError(t, err)
	require.Positive(t, rate)
	restored, err := mempool.RestoreFeeEstimator(shared.Save())
	require.NoError(t, err)
	require.Equal(t, int32(8), restored.LastKnownHeight())
	savedRate, err := restored.EstimateFee(1)
	require.NoError(t, err)
	require.Equal(t, rate, savedRate)

	// The first rollback is retained. The next exceeds the configured
	// history and must invalidate samples from the detached branch.
	notify(blockchain.NTBlockDisconnected, eight)
	require.Equal(t, int32(7), shared.LastKnownHeight())
	notify(blockchain.NTBlockDisconnected, seven)
	require.Equal(t, int32(mining.UnminedHeight), shared.LastKnownHeight())
	notify(blockchain.NTBlockConnected, makeBlock(6))
	require.Equal(t, int32(6), shared.LastKnownHeight())
}
