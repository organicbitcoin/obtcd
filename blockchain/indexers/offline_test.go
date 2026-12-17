// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package indexers

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestOfflineAddressRollbackFailure(t *testing.T) {
	for _, invalid := range []string{"unknown transaction", "missing output"} {
		t.Run(invalid, func(t *testing.T) {
			params := &chaincfg.ObtcRegTestParams
			db := createIndexersTestDB(t, params)
			chain, err := blockchain.New(&blockchain.Config{
				DB: db, ChainParams: params, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
			})
			require.NoError(t, err)
			txi := NewTxIndex(db)
			addr := NewAddrIndex(db, params)
			manager := NewManager(db, []Indexer{txi, addr})
			require.NoError(t, manager.Init(chain, nil))
			a, aScript := testAddressAndScript(t, params, 1)
			_, bScript := testAddressAndScript(t, params, 2)
			cb := makeCoinbaseTx(1, bScript, 1000)
			parent := chainhash.Hash{0xa1}
			if invalid == "missing output" {
				parent = cb.TxHash()
			}
			spend := makeSpendTx(parent, 5, bScript, 900)
			block := makeTestBlock(*params.GenesisHash, 11, 1, cb, spend)
			storeBlock(t, db, block)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return manager.ConnectBlock(tx, block, []blockchain.SpentTxOut{{PkScript: aScript}})
			}))
			cancel := make(chan struct{})
			close(cancel)
			_, err = manager.offlineAddressInputs(chain, block, cancel)
			require.ErrorIs(t, err, errInterruptRequested)
			var bad database.Error
			require.ErrorAs(t, manager.Init(chain, nil), &bad)
			require.Equal(t, database.ErrCorruption, bad.ErrorCode)
			assertIndexerTip(t, db, txi, block.Hash(), 1)
			assertIndexerTip(t, db, addr, block.Hash(), 1)
			require.Equal(t, []chainhash.Hash{spend.TxHash()}, addressIndexedTxHashes(t, addr, db, a))
		})
	}
}

// The chain has already disconnected these blocks and removed their spend
// journals. Optional indexes that were offline can still point at that fork.
func TestOfflineIndexRollback(t *testing.T) {
	for _, mode := range []string{"tx", "filters", "all", "address only"} {
		t.Run(mode, func(t *testing.T) {
			params := &chaincfg.ObtcRegTestParams
			db := createIndexersTestDB(t, params)
			chain, err := blockchain.New(&blockchain.Config{
				DB: db, ChainParams: params, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
			})
			require.NoError(t, err)
			txi := NewTxIndex(db)
			addr := NewAddrIndex(db, params)
			cf := NewCfIndex(db, params)
			indexes := []Indexer{txi, addr, cf}
			switch mode {
			case "tx":
				indexes = []Indexer{txi}
			case "filters":
				indexes = []Indexer{cf}
			case "address only":
				indexes = []Indexer{txi, addr}
			}
			manager := NewManager(db, indexes)
			require.NoError(t, manager.Init(chain, nil))
			a, aScript := testAddressAndScript(t, params, 1)
			b, bScript := testAddressAndScript(t, params, 2)
			c, cScript := testAddressAndScript(t, params, 3)
			first := makeTestBlock(*params.GenesisHash, 11, 1, makeCoinbaseTx(1, aScript, 1000))
			spend := makeSpendTx(*first.Transactions()[0].Hash(), 0, bScript, 900)
			child := makeSpendTx(spend.TxHash(), 0, cScript, 800)
			second := makeTestBlock(*first.Hash(), 12, 2, makeCoinbaseTx(2, aScript, 1000), spend, child)
			storeBlock(t, db, first)
			storeBlock(t, db, second)
			spent := []blockchain.SpentTxOut{{PkScript: aScript}, {PkScript: bScript}}
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := manager.ConnectBlock(tx, first, nil); err != nil {
					return err
				}
				if err := manager.ConnectBlock(tx, second, spent); err != nil {
					return err
				}
				// The transaction index can stay enabled while the address
				// index is offline. Then only raw orphan blocks retain the inputs.
				if mode == "address only" {
					if err := dbIndexDisconnectBlock(tx, txi, second, nil); err != nil {
						return err
					}
					return dbIndexDisconnectBlock(tx, txi, first, nil)
				}
				return nil
			}))
			_, err = chain.FetchSpendJournal(second)
			require.Error(t, err)
			require.NoError(t, manager.Init(chain, nil))
			for _, index := range indexes {
				assertIndexerTip(t, db, index, params.GenesisHash, 0)
			}
			if mode != "filters" {
				region, err := txi.TxBlockRegion(second.Transactions()[1].Hash())
				require.NoError(t, err)
				require.Nil(t, region)
			}
			if mode == "filters" || mode == "all" {
				filter, err := cf.FilterByBlockHash(second.Hash(), wire.GCSFilterRegular)
				require.NoError(t, err)
				require.Nil(t, filter)
			}
			if mode == "all" || mode == "address only" {
				for _, address := range []btcutil.Address{a, b, c} {
					require.Empty(t, addressIndexedTxHashes(t, addr, db, address))
				}
			}
			require.NoError(t, manager.Init(chain, nil))
		})
	}
}
