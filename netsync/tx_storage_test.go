// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestTransactionStorageFailure(t *testing.T) {
	for _, mode := range []string{"temporary", "corruption", "requested", "alternate"} {
		t.Run(mode, func(t *testing.T) {
			params := &chaincfg.ObtcRegTestParams
			if mode == "requested" || mode == "alternate" {
				params = currentSyncParams()
			}
			funding := reorgSpend(wire.OutPoint{Index: 1}, 50000)
			tx := reorgSpend(wire.OutPoint{Hash: *funding.Hash()}, 40000)
			failure := errors.New("temporary UTXO read failure")
			if mode == "corruption" {
				failure = database.Error{ErrorCode: database.ErrCorruption, Description: "unreadable UTXO"}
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
			sm, err := New(&Config{Chain: createNetsyncTestChain(t, params), TxMemPool: pool, MaxPeers: 2})
			require.NoError(t, err)
			t.Cleanup(func() { _ = sm.Stop() })
			p, received := observeSyncPeer(t, params, 0, syncServices)
			sm.handleNewPeerMsg(p)
			if mode == "requested" || mode == "alternate" {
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
				sm.handleTxMsg(&txMsg{peer: p, tx: tx})
				require.False(t, pool.HaveTransaction(tx.Hash()))
				require.Empty(t, sm.requestedTxns)
				require.Empty(t, sm.rejectedTxns)
				if mode == "alternate" {
					sm.handleDonePeerMsg(p)
				}
				unavailable = false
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
			if mode == "corruption" {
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
