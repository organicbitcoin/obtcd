// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"maps"
	"path/filepath"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Trigger an action between the database read and processing the block.
type rescanViewDB struct {
	database.DB
	after func()
	fail  error
}

func (db *rescanViewDB) View(fn func(database.Tx) error) error {
	if err := db.fail; err != nil {
		db.fail = nil
		return err
	}
	err := db.DB.View(fn)
	if f := db.after; f != nil {
		db.after = nil
		f()
	}
	return err
}

func newRescanViewRPC(t *testing.T, height int32) (*rpcServer, *rescanViewDB) {
	t.Helper()
	params := &chaincfg.ObtcRegTestParams
	raw, err := database.Create("ffldb", filepath.Join(t.TempDir(), "rescan"), params.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	db := &rescanViewDB{DB: raw}
	return newPreviewOnDB(t, db, height, 0), db
}

func TestRescanBlocksFilterLifecycle(t *testing.T) {
	s, db := newRescanViewRPC(t, 0)
	params := s.cfg.ChainParams
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), params)
	require.NoError(t, err)
	tpl, err := s.cfg.Generator.NewBlockTemplate(addr)
	require.NoError(t, err)
	cb := tpl.Block.Transactions[0]
	cb.TxOut[0].Value -= 1000
	cb.AddTxOut(wire.NewTxOut(1000, cb.TxOut[0].PkScript))
	tpl.Block.Header.MerkleRoot = cb.TxHash()
	processExpiryBlock(t, s, tpl.Block, true)
	first := tpl.Block.BlockHash().String()
	second := extendExpiryBranch(t, s, 2).BlockHash().String()
	third := extendExpiryBranch(t, s, 3).BlockHash().String()
	existing := wire.OutPoint{Hash: chainhash.Hash{10}, Index: 7}
	original := []btcjson.OutPoint{{Hash: existing.Hash.String(), Index: existing.Index}}
	newClient := func(t *testing.T) *wsClient {
		t.Helper()
		client := &wsClient{server: s, quit: make(chan struct{})}
		_, err := handleLoadTxFilter(client, btcjson.NewLoadTxFilterCmd(true, []string{addr.String()}, original))
		require.NoError(t, err)
		return client
	}

	t.Run("read error after match", func(t *testing.T) {
		client := newClient(t)
		db.after = func() {
			db.fail = database.Error{ErrorCode: database.ErrCorruption, Description: "fixture read failure"}
		}
		t.Cleanup(func() { db.after = nil; db.fail = nil })
		result, err := handleRescanBlocks(client, btcjson.NewRescanBlocksCmd([]string{first, second}))
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, btcjson.ErrRPCDatabase, rpcErr.Code)
		require.Nil(t, result)
		require.Len(t, client.filterData.unspent, 1)
		require.Contains(t, client.filterData.unspent, existing)
	})
	missing := database.Error{ErrorCode: database.ErrBlockNotFound, Description: "pruned body"}
	for _, tc := range []struct {
		name    string
		failure error
		code    btcjson.RPCErrorCode
	}{
		{"pruned", missing, btcjson.ErrRPCBlockNotFound},
		{"pruned pointer", &missing, btcjson.ErrRPCBlockNotFound},
		{"failed read", errors.Join(missing, errors.New("view failed")), btcjson.ErrRPCDatabase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newClient(t)
			before := maps.Clone(client.filterData.unspent)
			db.after = func() { db.fail = tc.failure }
			t.Cleanup(func() { db.after = nil; db.fail = nil })
			cmd := btcjson.NewRescanBlocksCmd([]string{first, second})
			result, err := handleRescanBlocks(client, cmd)
			require.Nil(t, result)
			requireQueryCode(t, err, tc.code)
			require.Equal(t, before, client.filterData.unspent)
			result, err = handleRescanBlocks(client, cmd)
			require.NoError(t, err)
			require.NotEmpty(t, result)
			require.NotEqual(t, before, client.filterData.unspent)
		})
	}
	t.Run("tip detached during read", func(t *testing.T) {
		client := newClient(t)
		hash := tpl.Block.BlockHash()
		db.after = func() { require.NoError(t, s.cfg.Chain.InvalidateBlock(&hash)) }
		t.Cleanup(func() { db.after = nil; require.NoError(t, s.cfg.Chain.ReconsiderBlock(&hash)) })
		result, err := handleRescanBlocks(client, btcjson.NewRescanBlocksCmd([]string{first}))
		require.ErrorIs(t, err, &ErrRescanReorg)
		require.Nil(t, result)
		require.Len(t, client.filterData.unspent, 1)
		require.Contains(t, client.filterData.unspent, existing)
	})
	t.Run("no filter", func(t *testing.T) {
		_, err := handleRescanBlocks(&wsClient{server: s}, btcjson.NewRescanBlocksCmd([]string{first}))
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, btcjson.ErrRPCMisc, rpcErr.Code)
	})
	for _, tc := range []struct {
		name   string
		hashes []string
		code   btcjson.RPCErrorCode
	}{
		{"gap", []string{first, third}, btcjson.ErrRPCInvalidParameter},
		{"repeat", []string{first, first}, btcjson.ErrRPCInvalidParameter},
		{"reversed", []string{first, params.GenesisHash.String()}, btcjson.ErrRPCInvalidParameter},
		{"unknown", []string{first, second, (chainhash.Hash{99}).String()}, btcjson.ErrRPCBlockNotFound},
		{"malformed", []string{first, "not-hex"}, btcjson.ErrRPCDecodeHexString},
		{"cancel during final read", []string{first}, 0},
		{"cancel between blocks", []string{first, second}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newClient(t)
			before := maps.Clone(client.filterData.unspent)
			if tc.code == 0 {
				db.after = func() { close(client.quit) }
				t.Cleanup(func() { db.after = nil })
			}
			result, err := handleRescanBlocks(client, btcjson.NewRescanBlocksCmd(tc.hashes))
			if tc.code == 0 {
				require.ErrorIs(t, err, ErrClientQuit)
			} else {
				var rpcErr *btcjson.RPCError
				require.ErrorAs(t, err, &rpcErr)
				require.Equal(t, tc.code, rpcErr.Code)
			}
			require.Nil(t, result)
			require.Equal(t, before, client.filterData.unspent)
		})
	}

	for _, reload := range []bool{false, true} {
		name := "add during scan"
		if reload {
			name = "reload during scan"
		}
		t.Run(name, func(t *testing.T) {
			client := newClient(t)
			added := wire.OutPoint{Hash: chainhash.Hash{22}, Index: 2}
			db.after = func() {
				cmd := btcjson.NewLoadTxFilterCmd(reload, nil, []btcjson.OutPoint{{Hash: added.Hash.String(), Index: added.Index}})
				_, err := handleLoadTxFilter(client, cmd)
				require.NoError(t, err)
			}
			t.Cleanup(func() { db.after = nil })
			result, err := handleRescanBlocks(client, btcjson.NewRescanBlocksCmd([]string{first, second}))
			require.NoError(t, err)
			require.Len(t, *result.(*[]btcjson.RescannedBlock), 1)
			final := client.filterData.unspent
			require.Contains(t, final, added)
			if reload {
				require.Len(t, final, 1)
			} else {
				require.Contains(t, final, existing)
				require.Len(t, final, 4)
			}
		})
	}

	t.Run("publish once", func(t *testing.T) {
		client := newClient(t)
		for _, list := range [][]string{nil, {second, third}} {
			result, err := handleRescanBlocks(client, btcjson.NewRescanBlocksCmd(list))
			require.NoError(t, err)
			require.Empty(t, *result.(*[]btcjson.RescannedBlock))
			require.Len(t, client.filterData.unspent, 1)
		}
		request := btcjson.NewRescanBlocksCmd([]string{first, second, third})
		for range 2 {
			result, err := handleRescanBlocks(client, request)
			require.NoError(t, err)
			require.Equal(t, []btcjson.RescannedBlock{{Hash: first, Transactions: []string{txHexString(cb)}}},
				*result.(*[]btcjson.RescannedBlock))
			require.Len(t, client.filterData.unspent, 3)
			require.Contains(t, client.filterData.unspent, existing)
		}
		spend := wire.NewMsgTx(1)
		for i := range 2 {
			op := wire.OutPoint{Hash: cb.TxHash(), Index: uint32(i)}
			require.Contains(t, client.filterData.unspent, op)
			spend.AddTxIn(wire.NewTxIn(&op, nil, nil))
		}
		clients := map[chan struct{}]*wsClient{client.quit: client}
		mgr := newWsNotificationManager(s)
		require.Contains(t, mgr.subscribedClients(btcutil.NewTx(spend), clients), client.quit)
		_, err := handleLoadTxFilter(client, btcjson.NewLoadTxFilterCmd(true, nil, original))
		require.NoError(t, err)
		require.Empty(t, mgr.subscribedClients(btcutil.NewTx(spend), clients))
		require.Contains(t, client.filterData.unspent, existing)
	})
}

func TestRescanFilterMatchesWithinRequest(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), params)
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	watched := wire.OutPoint{Hash: chainhash.Hash{0xab}, Index: 1}
	filter := newWSClientFilter([]btcutil.Address{addr}, []*wire.OutPoint{&watched})
	matches := make(map[wire.OutPoint]struct{})
	one := wire.NewMsgTx(1)
	one.AddTxIn(wire.NewTxIn(&watched, nil, nil))
	one.AddTxOut(wire.NewTxOut(3000, script))
	one.AddTxOut(wire.NewTxOut(2000, script))
	two := wire.NewMsgTx(1)
	for i := range 2 {
		op := wire.OutPoint{Hash: one.TxHash(), Index: uint32(i)}
		two.AddTxIn(wire.NewTxIn(&op, nil, nil))
	}
	two.AddTxOut(wire.NewTxOut(4000, script))
	three := wire.NewMsgTx(1)
	op := wire.OutPoint{Hash: two.TxHash()}
	three.AddTxIn(wire.NewTxIn(&op, nil, nil))
	three.AddTxOut(wire.NewTxOut(3000, []byte{txscript.OP_RETURN}))
	scan := func(txs ...*wire.MsgTx) []string {
		block := btcutil.NewBlock(&wire.MsgBlock{Transactions: txs})
		got, err := rescanBlockFilter(filter, matches, block, params, nil)
		require.NoError(t, err)
		return got
	}
	require.Equal(t, []string{txHexString(one), txHexString(two)}, scan(one, two))
	require.Equal(t, []string{txHexString(three)}, scan(three))
	require.Len(t, matches, 3)
	require.Len(t, filter.unspent, 1)
	require.Contains(t, filter.unspent, watched)
}

func TestConcurrentFilterUpdates(t *testing.T) {
	s := &rpcServer{cfg: rpcserverConfig{ChainParams: &chaincfg.ObtcRegTestParams}}
	client := &wsClient{server: s, quit: make(chan struct{})}
	op := func(n byte) btcjson.OutPoint {
		return btcjson.OutPoint{Hash: (chainhash.Hash{n}).String(), Index: uint32(n)}
	}
	load := func(reload bool, n byte) error {
		_, err := handleLoadTxFilter(client, btcjson.NewLoadTxFilterCmd(reload, nil, []btcjson.OutPoint{op(n)}))
		return err
	}
	require.NoError(t, load(true, 1))
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := range 4 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			for range 32 {
				if err := load(i == 0, byte(i+2)); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	close(start)
	workers.Wait()
	points := client.filterData.unspent
	require.NotContains(t, points, wire.OutPoint{Hash: chainhash.Hash{1}, Index: 1})
	require.Contains(t, points, wire.OutPoint{Hash: chainhash.Hash{2}, Index: 2})
	for i := byte(3); i <= 5; i++ {
		require.NoError(t, load(false, i))
	}
	require.Len(t, points, 4)
	// An invalid batch of additions must not apply its leading entry.
	_, err := handleLoadTxFilter(client, btcjson.NewLoadTxFilterCmd(false, nil, []btcjson.OutPoint{op(6), {Hash: "invalid"}}))
	var rpcErr *btcjson.RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, btcjson.ErrRPCInvalidParameter, rpcErr.Code)
	require.Len(t, points, 4)
}

func TestRescanFilterSnapshot(t *testing.T) {
	s, db := newRescanViewRPC(t, 0)
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), s.cfg.ChainParams)
	require.NoError(t, err)
	var blocks []string
	var want []btcjson.RescannedBlock
	for range 2 {
		tpl, err := s.cfg.Generator.NewBlockTemplate(addr)
		require.NoError(t, err)
		processExpiryBlock(t, s, tpl.Block, true)
		hash := tpl.Block.BlockHash().String()
		blocks = append(blocks, hash)
		want = append(want, btcjson.RescannedBlock{
			Hash: hash, Transactions: []string{txHexString(tpl.Block.Transactions[0])},
		})
	}
	client := &wsClient{server: s, quit: make(chan struct{})}
	_, err = handleLoadTxFilter(client, btcjson.NewLoadTxFilterCmd(true, nil, nil))
	require.NoError(t, err)

	// A wallet adds an address while the second block is being read.
	// Both blocks pay that address. A partial match is never correct.
	db.after = func() {
		db.after = func() {
			_, err := handleLoadTxFilter(client, btcjson.NewLoadTxFilterCmd(false, []string{addr.String()}, nil))
			require.NoError(t, err)
		}
	}
	cmd := btcjson.NewRescanBlocksCmd(blocks)
	first, err := handleRescanBlocks(client, cmd)
	require.NoError(t, err)
	require.Empty(t, *first.(*[]btcjson.RescannedBlock))
	require.Empty(t, client.filterData.unspent)
	second, err := handleRescanBlocks(client, cmd)
	require.NoError(t, err)
	require.Equal(t, want, *second.(*[]btcjson.RescannedBlock))
	require.Len(t, client.filterData.unspent, 2)
}

func TestRescanFilterCancellation(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), params)
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	filter := newWSClientFilter([]btcutil.Address{addr}, nil)
	for _, stage := range []string{"before first transaction", "inputs", "outputs", "next transaction"} {
		t.Run(stage, func(t *testing.T) {
			first, next := wire.NewMsgTx(1), wire.NewMsgTx(1)
			for i := range 300 {
				first.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: uint32(i)}, nil, nil))
				first.AddTxOut(wire.NewTxOut(1000, script))
			}
			next.AddTxOut(wire.NewTxOut(500, script))
			block := btcutil.NewBlock(&wire.MsgBlock{Transactions: []*wire.MsgTx{first, next}})
			matches := make(map[wire.OutPoint]struct{})
			calls := 0
			stopped := func() bool {
				calls++
				switch stage {
				case "inputs":
					return calls > 1
				case "outputs":
					return len(matches) > 0
				case "next transaction":
					return len(matches) == len(first.TxOut)
				default:
					return true
				}
			}
			got, err := rescanBlockFilter(filter.rescanSnapshot(), matches, block, params, stopped)
			require.ErrorIs(t, err, ErrClientQuit)
			require.Nil(t, got)
			require.Empty(t, filter.unspent)
			if stage == "outputs" {
				require.NotEmpty(t, matches)
				require.Less(t, len(matches), len(first.TxOut))
			}
		})
	}
}
