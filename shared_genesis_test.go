// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package main

import (
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/stretchr/testify/require"
)

// Run an action after genesis is committed but before the expiry metadata
// is created. This used to be a window for publishing an unusable store.
func genesisBeforeIndex(db database.DB, stop <-chan struct{}, action func()) error {
	p := &chaincfg.ObtcRegTestParams
	idx, err := expiryindex.NewExpiryIndex(db, p)
	if err != nil {
		return err
	}
	_, err = blockchain.New(&blockchain.Config{
		DB: db, ChainParams: p, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
		IndexManager: &expiryindex.SharedManager{ExpiryIndex: idx}, ReapPrefixSource: idx, Prune: 1536 << 20, Interrupt: stop,
		IndexManagerSetup: func(c *blockchain.BlockChain) error {
			idx.SetChainAccessor(blockchain.NewExpiryChainAccessor(c))
			action()
			return nil
		},
	})
	return err
}

// Simulate older, interrupted creation through the low-level store API.
// Opening a partial database at the final path must never initialize it
// again or assume that a missing checkpoint means it is safe to reset.
func TestSharedRefusePartialGenesis(t *testing.T) {
	p := &chaincfg.ObtcRegTestParams
	for _, stage := range []string{"before-genesis", "after-genesis", "complete"} {
		t.Run(stage, func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "store")
			db, err := sharedutxo.Open(dst, p)
			require.NoError(t, err)
			switch stage {
			case "after-genesis":
				stop := make(chan struct{})
				err := genesisBeforeIndex(db, stop, func() { close(stop) })
				require.ErrorIs(t, err, blockchain.ErrInterruptRequested)
			case "complete":
				require.NoError(t, checkTestGenesis(db))
			}
			require.NoError(t, db.Close())
			for i := 1; i <= 2; i++ {
				db, err = sharedutxo.OpenForNode(dst, p, func(database.DB) error {
					t.Fatal("attempt to initialize an existing store")
					return nil
				})
				require.NoError(t, err)
				require.NoError(t, db.View(func(tx database.Tx) error {
					require.Equal(t, stage != "before-genesis", tx.Metadata().Get([]byte("chainstate")) != nil)
					require.Equal(t, stage == "complete", tx.Metadata().Bucket([]byte("expiry-meta")) != nil)
					empty, err := sharedutxo.Empty(tx)
					require.NoError(t, err)
					require.True(t, empty)
					return nil
				}))
				s, err := newSharedChain(db, new(sharedFailure))
				t.Logf("stage=%s reopen=%d error=%v", stage, i, err)
				switch stage {
				case "before-genesis":
					require.ErrorContains(t, err, "missing shared chain state")
				case "after-genesis":
					require.ErrorContains(t, err, "missing or mixed shared expiry metadata")
				default:
					require.NoError(t, err)
					require.EqualValues(t, 0, s.chain.BestSnapshot().Height)
				}
				require.NoError(t, db.Close())
			}
		})
	}
}
