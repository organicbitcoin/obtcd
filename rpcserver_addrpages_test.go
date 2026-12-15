// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func addressRPCFixture(t *testing.T) (*rpcServer, btcutil.Address, []*btcutil.Tx) {
	t.Helper()
	params := &chaincfg.ObtcRegTestParams
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "index"), params.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	addr, err := btcutil.NewAddressPubKeyHash(bytes.Repeat([]byte{0x42}, 20), params)
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	idx, txi := indexers.NewAddrIndex(db, params), indexers.NewTxIndex(db)
	require.NoError(t, db.Update(txi.Create))
	require.NoError(t, db.Update(idx.Create))
	var parent chainhash.Hash
	var all []*btcutil.Tx
	for i := 0; i < 15; i++ {
		msg := wire.NewMsgTx(1)
		msg.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex}, []byte{1, byte(i + 1)}, nil))
		msg.AddTxOut(wire.NewTxOut(int64(100+i), script))
		msg.AddTxOut(wire.NewTxOut(int64(200+i), script))
		tx := btcutil.NewTx(msg)
		all = append(all, tx)
		if i >= 3 {
			// Use a synthetic input also pointing at the address. It and
			// both outputs must produce just one transaction per page.
			op := wire.OutPoint{Hash: chainhash.Hash{byte(i)}}
			msg.TxIn[0].PreviousOutPoint = op
			view := blockchain.NewUtxoViewpoint()
			view.Entries()[op] = blockchain.NewUtxoEntry(wire.NewTxOut(1000, script), 1, false)
			idx.AddUnconfirmedTx(tx, view)
			continue
		}
		raw := wire.NewMsgBlock(&wire.BlockHeader{PrevBlock: parent, Nonce: uint32(i)})
		require.NoError(t, raw.AddTransaction(msg))
		block := btcutil.NewBlock(raw)
		block.SetHeight(int32(i))
		require.NoError(t, db.Update(func(dbTx database.Tx) error {
			if err := dbTx.StoreBlock(block); err != nil {
				return err
			}
			if err := txi.ConnectBlock(dbTx, block, nil); err != nil {
				return err
			}
			return idx.ConnectBlock(dbTx, block, nil)
		}))
		parent = *block.Hash()
	}
	return &rpcServer{cfg: rpcserverConfig{DB: db, ChainParams: params, AddrIndex: idx, TxIndex: txi}}, addr, all
}

func TestAddressRPCPagesCrossMempoolBoundary(t *testing.T) {
	s, addr, all := addressRPCFixture(t)
	query := func(reverse bool, skip, count int) (interface{}, error) {
		zero := 0
		cmd := &btcjson.SearchRawTransactionsCmd{Address: addr.String(), Verbose: &zero, Count: &count, Skip: &skip, Reverse: &reverse}
		return handleSearchRawTransactions(s, cmd, nil)
	}
	var expected []string
	for _, tx := range all {
		encoded, err := messageToHex(tx.MsgTx())
		require.NoError(t, err)
		expected = append(expected, encoded)
	}
	check := func() {
		t.Helper()
		for _, reverse := range []bool{false, true} {
			want := slices.Clone(expected)
			if reverse {
				slices.Reverse(want)
			}
			for _, size := range []int{1, 2, 4, 11, 100} {
				var pages []string
				for skip := 0; skip < len(want); skip += size {
					res, err := query(reverse, skip, size)
					require.NoError(t, err)
					pages = append(pages, res.([]string)...)
				}
				require.Equal(t, want, pages)
			}
		}
	}
	check()
	idx := s.cfg.AddrIndex
	idx.AddUnconfirmedTx(all[3], blockchain.NewUtxoViewpoint())
	check()
	idx.RemoveUnconfirmedTx(all[3].Hash())
	moved := expected[3]
	expected = slices.Delete(expected, 3, 4)
	check()
	idx.AddUnconfirmedTx(all[3], blockchain.NewUtxoViewpoint())
	expected = append(expected, moved)
	check()
	if strconv.IntSize == 64 {
		huge := uint64(math.MaxUint32) + 1
		res, err := query(true, 1, int(huge-1))
		require.NoError(t, err)
		want := slices.Clone(expected)
		slices.Reverse(want)
		require.Equal(t, want[1:], res)
		for _, args := range [][2]int{{int(huge), 1}, {0, int(huge)}} {
			_, err := query(false, args[0], args[1])
			var rpcErr *btcjson.RPCError
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, btcjson.RPCErrorCode(btcjson.ErrRPCInvalidParameter), rpcErr.Code)
		}
	}
}

func TestAddressRPCMempoolPageBounds(t *testing.T) {
	s, addr, all := addressRPCFixture(t)
	got, skipped := fetchMempoolTxnsForAddress(s, addr, 1, math.MaxUint32, false)
	require.EqualValues(t, 1, skipped)
	require.Len(t, got, len(all)-4)
}

func TestAddressRPCMempoolParallelReads(t *testing.T) {
	s, addr, all := addressRPCFixture(t)
	idx := s.cfg.AddrIndex
	var wg sync.WaitGroup
	for i := 3; i < 7; i++ {
		tx := all[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			view := blockchain.NewUtxoViewpoint()
			for j := 0; j < 75; j++ {
				idx.RemoveUnconfirmedTx(tx.Hash())
				idx.AddUnconfirmedTx(tx, view)
				snapshot := idx.UnconfirmedTxnsForAddress(addr)
				seen := map[chainhash.Hash]bool{}
				for _, item := range snapshot {
					if seen[*item.Hash()] {
						t.Error("duplicate entry")
						return
					}
					seen[*item.Hash()] = true
				}
			}
		}()
	}
	wg.Wait()
	require.Len(t, idx.UnconfirmedTxnsForAddress(addr), len(all)-3)
}
