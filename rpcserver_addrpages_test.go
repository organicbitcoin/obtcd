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
	"github.com/btcsuite/btcd/mempool"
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
	// All of these transactions are confirmed but the pool has yet
	// to process the block notification. Skip counts still apply to
	// distinct transactions, even on a one-row reverse page.
	for _, tx := range all[:3] {
		idx.AddUnconfirmedTx(tx, blockchain.NewUtxoViewpoint())
	}
	check()
	for _, tx := range all[:3] {
		idx.RemoveUnconfirmedTx(tx.Hash())
	}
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
	require.NoError(t, s.cfg.DB.View(func(tx database.Tx) error {
		regions, pending, err := s.cfg.AddrIndex.TxPageForAddress(tx, addr, 4, math.MaxUint32, false)
		require.NoError(t, err)
		require.Empty(t, regions)
		require.Equal(t, all[4:], pending)
		return nil
	}))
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

// Database bytes are borrowed until View returns. Simulate a backend that
// immediately reuses those buffers after a read transaction.
type borrowedDB struct{ database.DB }

type borrowedTx struct {
	database.Tx
	data [][]byte
}

func (db borrowedDB) View(fn func(database.Tx) error) error {
	return db.DB.View(func(tx database.Tx) error {
		b := &borrowedTx{Tx: tx}
		err := fn(b)
		for _, buf := range b.data {
			clear(buf)
		}
		return err
	})
}

func (b *borrowedTx) borrow(data []byte) []byte {
	buf := bytes.Clone(data)
	b.data = append(b.data, buf)
	return buf
}

func (b *borrowedTx) FetchBlockRegion(r *database.BlockRegion) ([]byte, error) {
	data, err := b.Tx.FetchBlockRegion(r)
	return b.borrow(data), err
}
func (b *borrowedTx) FetchBlockRegions(rs []database.BlockRegion) ([][]byte, error) {
	var result [][]byte
	for i := range rs {
		buf, err := b.FetchBlockRegion(&rs[i])
		if err != nil {
			return nil, err
		}
		result = append(result, buf)
	}
	return result, nil
}

func TestAddressRPCBorrowsOnlyDuringRead(t *testing.T) {
	s, addr, all := addressRPCFixture(t)
	db := borrowedDB{s.cfg.DB}
	s.cfg.DB = db
	s.cfg.TxIndex = indexers.NewTxIndex(db)
	s.cfg.TxMemPool = &mempool.TxPool{}
	zero := 0
	id := all[1].Hash()
	want, err := messageToHex(all[1].MsgTx())
	require.NoError(t, err)
	t.Run("raw transaction", func(t *testing.T) {
		got, err := handleGetRawTransaction(s, &btcjson.GetRawTransactionCmd{Txid: id.String()}, nil)
		require.NoError(t, err)
		require.Equal(t, want, got)
	})
	t.Run("history", func(t *testing.T) {
		res, err := handleSearchRawTransactions(s, &btcjson.SearchRawTransactionsCmd{Address: addr.String(), Verbose: &zero}, nil)
		require.NoError(t, err)
		require.Equal(t, want, res.([]string)[1])
	})
	t.Run("previous outputs", func(t *testing.T) {
		msg := wire.NewMsgTx(1)
		for i := uint32(0); i < 2; i++ {
			msg.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: *id, Index: i}, nil, nil))
		}
		rows, err := fetchInputTxos(s, msg, nil)
		require.NoError(t, err)
		for i, in := range msg.TxIn {
			require.Equal(t, *all[1].MsgTx().TxOut[i], rows[in.PreviousOutPoint])
		}
	})
}

func TestAddressRPCRejectsMisdirectedLocation(t *testing.T) {
	s, _, all := addressRPCFixture(t)
	s.cfg.TxMemPool = &mempool.TxPool{}
	id := all[0].Hash()
	require.NoError(t, s.cfg.DB.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket([]byte("txbyhashidx"))
		return b.Put(id[:], bytes.Clone(b.Get(all[1].Hash()[:])))
	}))
	got, err := handleGetRawTransaction(s, &btcjson.GetRawTransactionCmd{Txid: id.String()}, nil)
	require.Error(t, err)
	require.Nil(t, got)
	msg := wire.NewMsgTx(1)
	msg.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: *id}, nil, nil))
	_, err = fetchInputTxos(s, msg, nil)
	require.Error(t, err)
}

func TestAddressPageIndexFailure(t *testing.T) {
	s, addr, all := addressRPCFixture(t)
	idx := s.cfg.AddrIndex
	regions, pending, err := idx.TxPageForAddress(nil, addr, 0, 3, false)
	require.Error(t, err)
	require.Nil(t, regions)
	require.Nil(t, pending)
	for _, reverse := range []bool{false, true} {
		// Break the location of one pending candidate only within this
		// transaction. Discard confirmed and pending rows on either path.
		err := s.cfg.DB.Update(func(tx database.Tx) error {
			bucket := tx.Metadata().Bucket([]byte("txbyhashidx"))
			id := all[8].Hash()
			require.NoError(t, bucket.Put(id[:], []byte{1}))
			confirmed, pending, err := idx.TxPageForAddress(tx, addr, 0, 100, reverse)
			require.Nil(t, confirmed)
			require.Nil(t, pending)
			return err
		})
		var dbErr database.Error
		require.ErrorAs(t, err, &dbErr)
		require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
		require.NoError(t, s.cfg.DB.View(func(tx database.Tx) error {
			confirmed, pending, err := idx.TxPageForAddress(tx, addr, 0, 100, reverse)
			require.Len(t, confirmed, 3)
			require.Len(t, pending, len(all)-3)
			return err
		}))
	}
}

func TestAddressQueryStopsBetweenParents(t *testing.T) {
	s, addr, all := addressRPCFixture(t)
	s.cfg.TxMemPool = &mempool.TxPool{}
	msg := wire.NewMsgTx(1)
	view := blockchain.NewUtxoViewpoint()
	for _, parent := range all[:3] {
		op := wire.OutPoint{Hash: *parent.Hash()}
		msg.AddTxIn(wire.NewTxIn(&op, nil, nil))
		view.Entries()[op] = blockchain.NewUtxoEntry(parent.MsgTx().TxOut[0], 1, true)
	}
	msg.AddTxOut(wire.NewTxOut(250, all[0].MsgTx().TxOut[0].PkScript))
	s.cfg.AddrIndex.AddUnconfirmedTx(btcutil.NewTx(msg), view)
	db := &rescanViewDB{DB: s.cfg.DB}
	s.cfg.TxIndex = indexers.NewTxIndex(db)
	cmd := &btcjson.SearchRawTransactionsCmd{
		Address: addr.EncodeAddress(), VinExtra: btcjson.Int(1),
		Reverse: btcjson.Bool(true), Count: btcjson.Int(1),
	}
	want, err := handleSearchRawTransactions(s, cmd, nil)
	require.NoError(t, err)
	require.Len(t, want.([]btcjson.SearchRawTransactionsResult)[0].Vin, 3)
	for _, shutdown := range []bool{false, true} {
		stop := make(chan struct{})
		s.quit = make(chan int)
		readSecond := false
		db.after = func() {
			if shutdown {
				close(s.quit)
			} else {
				close(stop)
			}
			db.after = func() { readSecond = true }
		}
		got, err := handleSearchRawTransactions(s, cmd, stop)
		require.ErrorIs(t, err, ErrClientQuit)
		require.Nil(t, got)
		require.False(t, readSecond, "continued resolving parents after cancellation")
		db.after = nil
		s.quit = make(chan int)
		got, err = handleSearchRawTransactions(s, cmd, nil)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

func TestAddressRPCPageDefaults(t *testing.T) {
	s, addr, all := addressRPCFixture(t)
	for _, reverse := range []bool{false, true} {
		cmd := &btcjson.SearchRawTransactionsCmd{
			Address: addr.String(), Verbose: btcjson.Int(0), Reverse: &reverse,
			Skip: btcjson.Int(-3), Count: btcjson.Int(-1),
		}
		page, err := handleSearchRawTransactions(s, cmd, nil)
		require.NoError(t, err)
		tx := all[0]
		if reverse {
			tx = all[len(all)-1]
		}
		want, err := messageToHex(tx.MsgTx())
		require.NoError(t, err)
		require.Equal(t, []string{want}, page)
	}

	// A zero-sized page still has an array result. It needs no DB read.
	s.cfg.DB = nil
	cmd := &btcjson.SearchRawTransactionsCmd{Address: addr.String(), Count: btcjson.Int(0)}
	page, err := handleSearchRawTransactions(s, cmd, nil)
	require.NoError(t, err)
	require.Equal(t, []btcjson.SearchRawTransactionsResult{}, page)
	cmd.Verbose = btcjson.Int(0)
	page, err = handleSearchRawTransactions(s, cmd, nil)
	require.NoError(t, err)
	require.Equal(t, []string{}, page)
}
