// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestRPCBlockPosition(t *testing.T) {
	s := newPreviewRPC(t, 3, 0)
	chain := s.cfg.Chain
	parent, err := chain.BlockHashByHeight(1)
	require.NoError(t, err)
	block, err := chain.BlockByHeight(2)
	require.NoError(t, err)
	tip := chain.BestSnapshot().Hash

	check := func(hash *chainhash.Hash, height int32, confirmations int64, next string) {
		t.Helper()
		header, err := handleGetBlockHeader(s, btcjson.NewGetBlockHeaderCmd(hash.String(), nil), nil)
		require.NoError(t, err)
		h := header.(btcjson.GetBlockHeaderVerboseResult)
		require.Equal(t, height, h.Height)
		require.Equal(t, confirmations, h.Confirmations)
		require.Equal(t, next, h.NextHash)
		for _, v := range []int{1, 2} {
			reply, err := handleGetBlock(s, btcjson.NewGetBlockCmd(hash.String(), &v), nil)
			require.NoError(t, err)
			b := reply.(btcjson.GetBlockVerboseResult)
			require.EqualValues(t, height, b.Height)
			require.Equal(t, confirmations, b.Confirmations)
			require.Equal(t, next, b.NextHash)
			if v == 2 {
				require.NotEmpty(t, b.RawTx)
				for _, tx := range b.RawTx {
					require.Equal(t, hash.String(), tx.BlockHash)
					require.EqualValues(t, max(0, confirmations), tx.Confirmations)
				}
			}
		}
	}

	check(parent, 1, 3, block.Hash().String())
	check(block.Hash(), 2, 2, tip.String())
	check(&tip, 3, 1, "")

	// A stored competing block has a height but no active successor.
	msg := block.MsgBlock().Copy()
	msg.Header.Nonce++
	other := btcutil.NewBlock(msg)
	main, orphan, err := chain.ProcessBlock(other, blockchain.BFNoPoWCheck)
	require.NoError(t, err)
	require.False(t, main || orphan)
	check(other.Hash(), 2, -1, "")
	_, err = chain.BlockHeightByHash(other.Hash())
	require.Error(t, err)

	// Moving the active tip onto the competing branch changes both
	// siblings' positions and the parent successor.
	require.NoError(t, chain.InvalidateBlock(block.Hash()))
	check(block.Hash(), 2, -1, "")
	check(&tip, 3, -1, "")
	check(parent, 1, 2, other.Hash().String())
	check(other.Hash(), 2, 1, "")
	require.NoError(t, chain.ReconsiderBlock(block.Hash()))
	check(block.Hash(), 2, 2, tip.String())
	check(&tip, 3, 1, "")
	check(other.Hash(), 2, -1, "")
}

func TestRPCUnknownBlockPosition(t *testing.T) {
	s := newPreviewRPC(t, 0, 0)
	hash := (chainhash.Hash{0xab}).String()
	v := 1
	_, blockErr := handleGetBlock(s, btcjson.NewGetBlockCmd(hash, &v), nil)
	_, headerErr := handleGetBlockHeader(s, btcjson.NewGetBlockHeaderCmd(hash, nil), nil)
	for _, err := range []error{blockErr, headerErr} {
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, btcjson.ErrRPCBlockNotFound, rpcErr.Code)
	}
}

// Read the large witness blocks used by the wire benchmarks through
// ffldb and the raw RPC path, including the final partial encoder chunk.
func TestGetBlockRawWireRecords(t *testing.T) {
	files, err := filepath.Glob("wire/testdata/block-*.blk")
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(files), 2)
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "blocks"), wire.MainNet)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	s := &rpcServer{cfg: rpcserverConfig{DB: db}}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			raw, err := os.ReadFile(file)
			require.NoError(t, err)
			block, err := btcutil.NewBlockFromBytes(raw)
			require.NoError(t, err)
			require.Greater(t, len(raw), block.MsgBlock().SerializeSizeStripped())
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return tx.StoreBlock(block)
			}))

			verbosity := 0
			cmd := btcjson.NewGetBlockCmd(block.Hash().String(), &verbosity)
			result, err := handleGetBlock(s, cmd, nil)
			require.NoError(t, err)
			encoded := result.(string)
			require.Len(t, encoded, hex.EncodedLen(len(raw)))
			require.True(t, hex.EncodeToString(raw) == encoded, "serialized block changed")
		})
	}
}

func TestRPCBlockLookupIdentity(t *testing.T) {
	s := newPreviewRPC(t, 3, 0)
	hash := s.cfg.Chain.BestSnapshot().Hash
	previous, err := s.cfg.Chain.BlockHashByHeight(2)
	require.NoError(t, err)
	tracked := &verifyReadDB{DB: s.cfg.DB}
	s.cfg.DB = tracked
	for v := 0; v <= 2; v++ {
		cmd := btcjson.NewGetBlockCmd(hash.String(), &v)
		expected, err := handleGetBlock(s, cmd, nil)
		require.NoError(t, err)
		tracked.redirect = map[chainhash.Hash]chainhash.Hash{hash: *previous}
		got, err := handleGetBlock(s, cmd, nil)
		requireQueryCode(t, err, btcjson.ErrRPCDatabase)
		require.Nil(t, got)
		tracked.redirect = nil
		got, err = handleGetBlock(s, cmd, nil)
		require.NoError(t, err)
		require.Equal(t, expected, got)
	}

	// A short header, a body cut off after the header and a read that
	// spans the next record all indicate a failed storage read.
	block, err := s.cfg.Chain.BlockByHash(&hash)
	require.NoError(t, err)
	record, err := block.Bytes()
	require.NoError(t, err)
	for _, read := range []struct {
		name string
		data []byte
	}{
		{"short header", record[:wire.MaxBlockHeaderPayload-1]},
		{"only header", record[:wire.MaxBlockHeaderPayload]},
		{"no transactions", append(record[:wire.MaxBlockHeaderPayload:wire.MaxBlockHeaderPayload], 0)},
		{"short transaction", record[:len(record)-1]},
		{"next record", append(record[:len(record):len(record)], record...)},
	} {
		t.Run(read.name, func(t *testing.T) {
			tracked.record = read.data
			for v := 0; v <= 2; v++ {
				cmd := btcjson.NewGetBlockCmd(hash.String(), &v)
				got, err := handleGetBlock(s, cmd, nil)
				requireQueryCode(t, err, btcjson.ErrRPCDatabase)
				require.Nil(t, got)
			}
		})
	}
	tracked.record = nil

	// Alternate accepted spellings must use the same canonical hash in
	// header, block and transaction results.
	genesis := s.cfg.ChainParams.GenesisHash.String()
	query := strings.ToUpper(strings.TrimLeft(genesis, "0"))
	require.NotEqual(t, genesis, query)
	header, err := handleGetBlockHeader(s, btcjson.NewGetBlockHeaderCmd(query, nil), nil)
	require.NoError(t, err)
	require.Equal(t, genesis, header.(btcjson.GetBlockHeaderVerboseResult).Hash)
	for v := 1; v <= 2; v++ {
		reply, err := handleGetBlock(s, btcjson.NewGetBlockCmd(query, &v), nil)
		require.NoError(t, err)
		block := reply.(btcjson.GetBlockVerboseResult)
		require.Equal(t, genesis, block.Hash)
		for _, tx := range block.RawTx {
			require.Equal(t, block.Hash, tx.BlockHash)
		}
	}
}
