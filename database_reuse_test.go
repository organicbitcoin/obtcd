// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/binary"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Populate only the height records inspected by the read-only reuse check.
// The source is always a new local ffldb. No network history is required.
func TestNodeDatabaseReuseFork(t *testing.T) {
	anchor, err := chainhash.NewHashFromStr(chaincfg.ObtcMainNet72hForkHash)
	require.NoError(t, err)
	const fork = chaincfg.ObtcMainNet72hForkHeight
	const first = chaincfg.ObtcMainNet72hFirstBlockHeight
	for _, tc := range []struct {
		name   string
		height int32
		want   string
	}{
		{"uninitialized", 0, "state"},
		{"absent anchor", fork, "fork anchor"},
		{"wrong anchor", fork, "fork anchor mismatch"},
		{"anchor", fork, ""},
		{"tip disagrees with anchor", fork, "tip"},
		{"missing first block", first, "first block"},
		{"different parent", first, "parent"},
		{"different bits", first, "bits"},
		{"tip disagrees with first", first, "tip"},
		{"first block", first, ""},
		{"later block", first + 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startupDBPath(t, &obtcMainNet72hParams)
			cfg.ObtcMainNet72h = true
			cfg.ReuseMainNetDB72h = true
			db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "source"), wire.MainNet)
			require.NoError(t, err)
			defer func() { require.NoError(t, db.Close()) }()
			if tc.height > 0 {
				_, err = blockchain.New(&blockchain.Config{DB: db, ChainParams: &chaincfg.MainNetParams, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
				require.NoError(t, err)
				require.NoError(t, db.Update(func(tx database.Tx) error {
					meta := tx.Metadata()
					heights := meta.Bucket([]byte("heightidx"))
					hashes := meta.Bucket([]byte("hashidx"))
					put := func(h int32, hash chainhash.Hash) error {
						var key [4]byte
						binary.LittleEndian.PutUint32(key[:], uint32(h))
						if err := hashes.Put(hash[:], key[:]); err != nil {
							return err
						}
						return heights.Put(key[:], hash[:])
					}
					tip := *anchor
					if tc.name == "wrong anchor" {
						tip[0]++
					}
					if tc.name != "absent anchor" {
						if err := put(fork, tip); err != nil {
							return err
						}
					}
					if tc.height >= first && tc.name != "missing first block" {
						header := wire.BlockHeader{Version: 1, PrevBlock: tip, Timestamp: time.Unix(100, 0), Bits: chaincfg.ObtcMainNet72hParams.ForkDAAForkResetBits}
						if tc.name == "different bits" {
							header.Bits++
						}
						if tc.name == "different parent" {
							header.PrevBlock[0]++
						}
						msg := &wire.MsgBlock{Header: header}
						tip = msg.BlockHash()
						if err := put(first, tip); err != nil {
							return err
						}
						if err := tx.StoreBlock(btcutil.NewBlock(msg)); err != nil {
							return err
						}
						// Exercise the pre-migration path. The current header index
						// is exercised by TestFlushOnPrune with real historical rows.
						if err := meta.DeleteBucket([]byte("blockheaderidx")); err != nil {
							return err
						}
						if tc.height > first {
							tip = chainhash.Hash{33}
							if err := put(tc.height, tip); err != nil {
								return err
							}
						}
					}
					if tc.name == "tip disagrees with anchor" || tc.name == "tip disagrees with first" {
						tip[1]++
					}
					key := []byte("chainstate")
					raw := append([]byte(nil), meta.Get(key)...)
					copy(raw, tip[:])
					binary.LittleEndian.PutUint32(raw[chainhash.HashSize:], uint32(tc.height))
					return meta.Put(key, raw)
				}))
			}
			store := &startupPruneView{DB: db}
			err = verifyObtcMainNet72hDatabase(store)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, 1, store.views)
		})
	}
}
