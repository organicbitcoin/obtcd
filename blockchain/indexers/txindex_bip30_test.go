// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package indexers

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func txIndexFixture(t *testing.T, height int32) *btcutil.Block {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("../expiryindex/testdata/bip30-%d.hex", height))
	require.NoError(t, err)
	raw, err := hex.DecodeString(string(bytes.Join(bytes.Fields(data), nil)))
	require.NoError(t, err)
	block, err := btcutil.NewBlockFromBytes(raw)
	require.NoError(t, err)
	block.SetHeight(height)
	return block
}

func TestTxIndexDisconnectBIP30(t *testing.T) {
	for _, pair := range blockchain.BIP30Replacements() {
		t.Run(fmt.Sprint(pair.RepeatHeight), func(t *testing.T) {
			db := createIndexersTestDB(t, &chaincfg.ObtcRegTestParams)
			first := txIndexFixture(t, pair.OriginalHeight)
			repeat := txIndexFixture(t, pair.RepeatHeight)
			storeBlock(t, db, first)
			storeBlock(t, db, repeat)
			idx := NewTxIndex(db)
			require.NoError(t, db.Update(idx.Create))
			// Seed only the two parent mappings. The internal IDs need
			// not be the corresponding heights in older databases.
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := dbPutBlockIDIndexEntry(tx, &first.MsgBlock().Header.PrevBlock, 70); err != nil {
					return err
				}
				return dbPutBlockIDIndexEntry(tx, &repeat.MsgBlock().Header.PrevBlock, 130)
			}))
			add := func(block *btcutil.Block) {
				t.Helper()
				require.NoError(t, db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, block, nil) }))
			}
			check := func(want *btcutil.Block) {
				t.Helper()
				region, err := idx.TxBlockRegion(&pair.OutPoint.Hash)
				require.NoError(t, err)
				if want == nil {
					require.Nil(t, region)
					return
				}
				require.NotNil(t, region)
				require.Equal(t, want.Hash(), region.Hash)
				require.Equal(t, pair.OutPoint.Hash, *fetchTxHashFromRegion(t, db, region))
			}
			add(first)
			check(first)
			for i := 0; i < 2; i++ {
				add(repeat)
				check(repeat)
				idx = NewTxIndex(db)
				require.NoError(t, idx.Init())
				abort := errors.New("abort after undo")
				err := db.Update(func(tx database.Tx) error {
					if err := idx.DisconnectBlock(tx, repeat, nil); err != nil {
						return err
					}
					return abort
				})
				require.ErrorIs(t, err, abort)
				check(repeat)
				require.NoError(t, db.Update(func(tx database.Tx) error { return idx.DisconnectBlock(tx, repeat, nil) }))
				check(first)
			}
			require.NoError(t, db.Update(func(tx database.Tx) error { return idx.DisconnectBlock(tx, first, nil) }))
			check(nil)
		})
	}
}
