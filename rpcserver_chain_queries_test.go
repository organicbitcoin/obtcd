// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func requireQueryCode(t *testing.T, err error, want btcjson.RPCErrorCode) {
	t.Helper()
	var rpcErr *btcjson.RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, want, rpcErr.Code)
}

func TestBlockQueryVerbosity(t *testing.T) {
	s := newPreviewRPC(t, 3, 0)
	block, err := s.cfg.Chain.BlockByHeight(2)
	require.NoError(t, err)
	hash := block.Hash().String()
	query := func(v *int) (interface{}, error) {
		return handleGetBlock(s, btcjson.NewGetBlockCmd(hash, v), nil)
	}
	t.Run("default", func(t *testing.T) {
		got, err := query(nil)
		require.NoError(t, err)
		explicit, err := query(btcjson.Int(1))
		require.NoError(t, err)
		require.Equal(t, explicit, got)
		info := got.(btcjson.GetBlockVerboseResult)
		require.Equal(t, []string{block.Transactions()[0].Hash().String()}, info.Tx)
		require.Empty(t, info.RawTx)
	})
	t.Run("serialized", func(t *testing.T) {
		got, err := query(btcjson.Int(0))
		require.NoError(t, err)
		raw, err := block.Bytes()
		require.NoError(t, err)
		require.Equal(t, hex.EncodeToString(raw), got)
	})
	t.Run("expanded", func(t *testing.T) {
		got, err := query(btcjson.Int(2))
		require.NoError(t, err)
		info := got.(btcjson.GetBlockVerboseResult)
		require.Empty(t, info.Tx)
		require.Len(t, info.RawTx, 1)
		require.Equal(t, hash, info.RawTx[0].BlockHash)
		require.Equal(t, block.Transactions()[0].Hash().String(), info.RawTx[0].Txid)
		require.EqualValues(t, 2, info.RawTx[0].Confirmations)
	})
	for _, v := range []int{-1, 3, math.MinInt, math.MaxInt} {
		t.Run(fmt.Sprintf("invalid-%d", v), func(t *testing.T) {
			result, err := query(&v)
			requireQueryCode(t, err, btcjson.ErrRPCInvalidParameter)
			require.Nil(t, result)
		})
	}
}

func TestHeaderLocatorQueries(t *testing.T) {
	s := newPreviewRPC(t, 5, 0)
	s.cfg.SyncMgr = &rpcSyncMgr{server: &server{chain: s.cfg.Chain}}
	var h, encoded []string
	for height := int32(0); height <= 5; height++ {
		block, err := s.cfg.Chain.BlockByHeight(height)
		require.NoError(t, err)
		data, err := block.Bytes()
		require.NoError(t, err)
		encoded = append(encoded, hex.EncodeToString(data[:wire.MaxBlockHeaderPayload]))
		h = append(h, block.Hash().String())
	}
	missing := chainhash.Hash{0xab}.String()
	for _, tc := range []struct {
		name     string
		locators []string
		stop     string
		heights  []int
	}{
		{"empty", nil, "", nil},
		{"by-hash", nil, h[2], []int{2}},
		{"by-genesis", nil, h[0], []int{0}},
		{"unknown-stop", nil, missing, nil},
		{"unknown-locator", []string{missing}, h[2], []int{1, 2}},
		{"unknown-before-known", []string{missing, h[2], h[0]}, h[4], []int{3, 4}},
		{"first-known", []string{h[1], h[3]}, h[3], []int{2, 3}},
		{"stop-behind", []string{h[3]}, h[1], []int{4, 5}},
		{"unknown-end", []string{h[3]}, missing, []int{4, 5}},
		{"up-to-tip", []string{strings.ToUpper(h[2])}, "", []int{3, 4, 5}},
		{"at-tip", []string{h[5], h[0]}, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := handleGetHeaders(s, btcjson.NewGetHeadersCmd(tc.locators, tc.stop), nil)
			require.NoError(t, err)
			want := make([]string, len(tc.heights))
			for i, height := range tc.heights {
				want[i] = encoded[height]
			}
			require.Equal(t, want, got)
			if len(want) == 0 {
				b, err := json.Marshal(got)
				require.NoError(t, err)
				require.Equal(t, "[]", string(b))
			}
		})
	}
	for _, cmd := range []*btcjson.GetHeadersCmd{
		btcjson.NewGetHeadersCmd([]string{h[1], "zz"}, h[3]),
		btcjson.NewGetHeadersCmd(nil, "xx"),
		btcjson.NewGetHeadersCmd([]string{strings.Repeat("0", 65)}, ""),
	} {
		reply, err := handleGetHeaders(s, cmd, nil)
		requireQueryCode(t, err, btcjson.ErrRPCDecodeHexString)
		require.Nil(t, reply)
	}

	// A detached locator falls back to the next active ancestor.
	tip := s.cfg.Chain.BestSnapshot().Hash
	require.NoError(t, s.cfg.Chain.InvalidateBlock(&tip))
	args := btcjson.NewGetHeadersCmd([]string{h[5], h[2]}, h[5])
	got, err := handleGetHeaders(s, args, nil)
	require.NoError(t, err)
	require.Equal(t, encoded[3:5], got)
	require.NoError(t, s.cfg.Chain.ReconsiderBlock(&tip))
	got, err = handleGetHeaders(s, args, nil)
	require.NoError(t, err)
	require.Equal(t, []string{}, got)
}

func TestChainTipQueries(t *testing.T) {
	s := newPreviewRPC(t, 2, 0)
	check := func(height int32) {
		t.Helper()
		best := s.cfg.Chain.BestSnapshot()
		hash := best.Hash.String()
		require.Equal(t, height, best.Height)
		got, err := handleGetBestBlock(s, nil, nil)
		require.NoError(t, err)
		require.Equal(t, &btcjson.GetBestBlockResult{Hash: hash, Height: height}, got)
		got, err = handleGetBestBlockHash(s, nil, nil)
		require.NoError(t, err)
		require.Equal(t, hash, got)
		got, err = handleGetBlockCount(s, nil, nil)
		require.NoError(t, err)
		require.Equal(t, int64(height), got)
		got, err = handleGetCurrentNet(s, nil, nil)
		require.NoError(t, err)
		require.Equal(t, s.cfg.ChainParams.Net, got)
		got, err = handleGetDifficulty(s, nil, nil)
		require.NoError(t, err)
		require.Equal(t, 1.0, got)
	}
	tip := s.cfg.Chain.BestSnapshot().Hash
	check(2)
	require.NoError(t, s.cfg.Chain.InvalidateBlock(&tip))
	check(1)
	require.NoError(t, s.cfg.Chain.ReconsiderBlock(&tip))
	check(2)
}
