// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/hex"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Extend the borrowedDB region test backend to cover blocks and metadata.
// Only the temporary copies are reclaimed when the read transaction ends.
func (tx *borrowedTx) FetchBlock(hash *chainhash.Hash) ([]byte, error) {
	raw, err := tx.Tx.FetchBlock(hash)
	return tx.borrow(raw), err
}

type sourceBucket = database.Bucket

type borrowedBucket struct {
	sourceBucket
	tx *borrowedTx
}

func (tx *borrowedTx) Metadata() database.Bucket {
	return borrowedBucket{tx.Tx.Metadata(), tx}
}

func (b borrowedBucket) Bucket(key []byte) database.Bucket {
	child := b.sourceBucket.Bucket(key)
	if child == nil {
		return nil
	}
	return borrowedBucket{child, b.tx}
}

func (b borrowedBucket) Get(key []byte) []byte {
	return b.tx.borrow(b.sourceBucket.Get(key))
}

func TestBlockReadLifetime(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "blocks"), params.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	reused := borrowedDB{db}
	chain, err := blockchain.New(&blockchain.Config{
		DB: reused, ChainParams: params, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
	})
	require.NoError(t, err)
	s := &rpcServer{cfg: rpcserverConfig{DB: reused, Chain: chain, ChainParams: params}}
	genesis := btcutil.NewBlock(params.GenesisBlock.Copy())
	want, err := genesis.Bytes()
	require.NoError(t, err)
	hash := genesis.Hash()
	t.Run("block bytes", func(t *testing.T) {
		got, err := chain.BlockByHash(hash)
		require.NoError(t, err)
		raw, err := got.Bytes()
		require.NoError(t, err)
		require.Equal(t, want, raw)
	})
	t.Run("transaction IDs", func(t *testing.T) {
		got, err := chain.BlockByHeight(0)
		require.NoError(t, err)
		require.Equal(t, genesis.Transactions()[0].Hash(), got.Transactions()[0].Hash())
	})
	t.Run("default RPC", func(t *testing.T) {
		reply, err := handleGetBlock(s, btcjson.NewGetBlockCmd(hash.String(), nil), nil)
		require.NoError(t, err)
		require.Equal(t, []string{genesis.Transactions()[0].Hash().String()},
			reply.(btcjson.GetBlockVerboseResult).Tx)
	})
	for _, verbosity := range []int{0, 1, 2} {
		t.Run([]string{"raw RPC", "transaction IDs RPC", "full RPC"}[verbosity], func(t *testing.T) {
			reply, err := handleGetBlock(s, btcjson.NewGetBlockCmd(hash.String(), &verbosity), nil)
			require.NoError(t, err)
			if verbosity == 0 {
				require.Equal(t, hex.EncodeToString(want), reply)
				return
			}
			got := reply.(btcjson.GetBlockVerboseResult)
			require.EqualValues(t, len(want), got.Size)
			require.Equal(t, genesis.MsgBlock().Header.MerkleRoot.String(), got.MerkleRoot)
			id := genesis.Transactions()[0].Hash().String()
			if verbosity == 1 {
				require.Equal(t, []string{id}, got.Tx)
			} else {
				require.Len(t, got.RawTx, 1)
				require.Equal(t, id, got.RawTx[0].Txid)
			}
		})
	}

	idx := indexers.NewCfIndex(db, params)
	require.NoError(t, db.Update(idx.Create))
	require.NoError(t, db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, genesis, nil) }))
	checked := indexers.NewCfIndex(reused, params)
	type single func(*chainhash.Hash, wire.FilterType) ([]byte, error)
	type batch func([]*chainhash.Hash, wire.FilterType) ([][]byte, error)
	for _, tc := range []struct {
		name          string
		original, one single
		many          batch
	}{
		{"filter", idx.FilterByBlockHash, checked.FilterByBlockHash, checked.FiltersByBlockHashes},
		{"header", idx.FilterHeaderByBlockHash, checked.FilterHeaderByBlockHash, checked.FilterHeadersByBlockHashes},
		{"hash", idx.FilterHashByBlockHash, checked.FilterHashByBlockHash, checked.FilterHashesByBlockHashes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := tc.original(hash, wire.GCSFilterRegular)
			require.NoError(t, err)
			require.NotEmpty(t, want)
			got, err := tc.one(hash, wire.GCSFilterRegular)
			require.NoError(t, err)
			require.Equal(t, want, got)
			missing := chainhash.Hash{0xaa}
			page, err := tc.many([]*chainhash.Hash{hash, &missing, hash}, wire.GCSFilterRegular)
			require.NoError(t, err)
			require.Equal(t, [][]byte{want, nil, want}, page)
		})
	}
}
