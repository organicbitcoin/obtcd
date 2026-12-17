// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Return an error after the callback has populated its result. The RPC
// must discard those bytes when the database reports a failed read.
type failedFilterView struct{ database.DB }

func (db failedFilterView) View(fn func(database.Tx) error) error {
	if err := db.DB.View(fn); err != nil {
		return err
	}
	return errors.New("test filter read failed")
}

func TestCommittedFilterRPC(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "filters"), params.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	idx := indexers.NewCfIndex(db, params)
	require.NoError(t, db.Update(idx.Create))
	block := btcutil.NewBlock(params.GenesisBlock.Copy())
	connect := func(tx database.Tx) error { return idx.ConnectBlock(tx, block, nil) }
	require.NoError(t, db.Update(connect))
	const regular = wire.GCSFilterRegular
	hash := block.Hash()
	raw, err := idx.FilterByBlockHash(hash, regular)
	require.NoError(t, err)
	require.NotEmpty(t, raw)
	header, err := idx.FilterHeaderByBlockHash(hash, regular)
	require.NoError(t, err)
	wantHeader, err := chainhash.NewHash(header)
	require.NoError(t, err)
	checked := indexers.NewCfIndex(borrowedDB{db}, params)
	failed := indexers.NewCfIndex(failedFilterView{db}, params)
	for _, tc := range []struct {
		name, want string
		call       func(*rpcServer, string, wire.FilterType) (interface{}, error)
	}{
		{"filter", hex.EncodeToString(raw), func(s *rpcServer, h string, kind wire.FilterType) (interface{}, error) {
			return handleGetCFilter(s, btcjson.NewGetCFilterCmd(h, kind), nil)
		}},
		{"header", wantHeader.String(), func(s *rpcServer, h string, kind wire.FilterType) (interface{}, error) {
			return handleGetCFilterHeader(s, btcjson.NewGetCFilterHeaderCmd(h, kind), nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &rpcServer{cfg: rpcserverConfig{CfIndex: checked}}
			for _, bad := range []struct {
				name  string
				index *indexers.CfIndex
				hash  string
				kind  wire.FilterType
				code  btcjson.RPCErrorCode
			}{
				{"disabled", nil, hash.String(), regular, btcjson.ErrRPCNoCFIndex},
				{"invalid hash", checked, "not-hex", regular, btcjson.ErrRPCDecodeHexString},
				{"unsupported", checked, hash.String(), 255, btcjson.ErrRPCInvalidParameter},
				{"unknown", checked, (chainhash.Hash{0xab}).String(), regular, btcjson.ErrRPCBlockNotFound},
				{"failed view", failed, hash.String(), regular, btcjson.ErrRPCDatabase},
			} {
				t.Run(bad.name, func(t *testing.T) {
					server := &rpcServer{cfg: rpcserverConfig{CfIndex: bad.index}}
					got, err := tc.call(server, bad.hash, bad.kind)
					var rpcErr *btcjson.RPCError
					require.ErrorAs(t, err, &rpcErr)
					require.Equal(t, bad.code, rpcErr.Code)
					require.Nil(t, got)
				})
			}
			got, err := tc.call(s, hash.String(), regular)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.NoError(t, db.Update(func(tx database.Tx) error { return idx.DisconnectBlock(tx, block, nil) }))
			t.Run("disconnected", func(t *testing.T) {
				got, err := tc.call(s, hash.String(), regular)
				var rpcErr *btcjson.RPCError
				require.ErrorAs(t, err, &rpcErr)
				require.Equal(t, btcjson.ErrRPCBlockNotFound, rpcErr.Code)
				require.Nil(t, got)
			})
			require.NoError(t, db.Update(connect))
			got, err = tc.call(s, hash.String(), regular)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	// A nonempty header with the wrong length must never produce a
	// successful response containing the requested block hash.
	for _, size := range []int{chainhash.HashSize - 1, chainhash.HashSize + 1} {
		t.Run(fmt.Sprintf("header_size_%d", size), func(t *testing.T) {
			require.NoError(t, db.Update(func(tx database.Tx) error {
				bucket := tx.Metadata().Bucket(idx.Key()).Bucket([]byte("cf0headerbyhashidx"))
				return bucket.Put(hash[:], make([]byte, size))
			}))
			s := &rpcServer{cfg: rpcserverConfig{CfIndex: checked}}
			got, err := handleGetCFilterHeader(s, btcjson.NewGetCFilterHeaderCmd(hash.String(), regular), nil)
			var rpcErr *btcjson.RPCError
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, btcjson.ErrRPCDatabase, rpcErr.Code)
			require.Nil(t, got)
		})
	}
}
