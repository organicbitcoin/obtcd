// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package indexers

import (
	"bytes"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type interruptAfterLookupDB struct {
	database.DB
	stop  chan struct{}
	views int
}

func (db *interruptAfterLookupDB) View(fn func(database.Tx) error) error {
	db.views++
	err := db.DB.View(fn)
	if db.views == 1 {
		close(db.stop)
	}
	return err
}

// Exercise three sources in a single rollback. The first transaction is
// indexed, the second is only on disk and the third is in the block being
// disconnected. Neither map iteration nor the order of the sources may
// change the order of the returned scripts.
func TestOfflineAddressInputOrder(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	db := createIndexersTestDB(t, params)
	chain, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: params, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
	})
	require.NoError(t, err)
	txi := NewTxIndex(db)
	addr := NewAddrIndex(db, params)
	m := NewManager(db, []Indexer{txi, addr})
	require.NoError(t, m.Init(chain, nil))
	var scripts [6][]byte
	for i := range scripts {
		_, scripts[i] = testAddressAndScript(t, params, byte(i+1))
	}

	indexed := makeCoinbaseTx(1, scripts[0], 1000)
	indexed.AddTxOut(wire.NewTxOut(1000, scripts[1]))
	first := makeTestBlock(*params.GenesisHash, 21, 1, indexed)
	storeBlock(t, db, first)
	require.NoError(t, db.Update(func(tx database.Tx) error { return m.ConnectBlock(tx, first, nil) }))
	disk := makeCoinbaseTx(2, scripts[2], 1000)
	disk.AddTxOut(wire.NewTxOut(1000, scripts[3]))
	second := makeTestBlock(*first.Hash(), 22, 2, disk)
	storeBlock(t, db, second)
	local := makeSpendTx(indexed.TxHash(), 1, scripts[4], 900)
	spend := makeSpendTx(disk.TxHash(), 1, scripts[5], 800)
	for _, hash := range []chainhash.Hash{local.TxHash(), indexed.TxHash(), disk.TxHash()} {
		spend.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: hash}, nil, nil))
	}
	third := makeTestBlock(*second.Hash(), 23, 3, makeCoinbaseTx(3, scripts[5], 1000), local, spend)
	want := []int{1, 3, 4, 0, 2}
	for range 2 {
		got, err := m.offlineInputs(chain, addr, third, nil)
		require.NoError(t, err)
		require.Len(t, got, len(want))
		for i, j := range want {
			require.Equal(t, scripts[j], got[i].PkScript)
			// Rollback results must not retain the block's script buffers.
			got[i].PkScript[0] ^= 0xff
			require.NotEqual(t, scripts[j], got[i].PkScript)
		}
	}

	// Only the built-in optional indexes may bypass the missing journal.
	type journalIndex struct{ Indexer }
	_, err = chain.FetchSpendJournal(third)
	require.Error(t, err)
	_, journalErr := m.offlineInputs(chain, journalIndex{addr}, third, nil)
	require.EqualError(t, journalErr, err.Error())

	// A failed index read cannot be silently retried as a missing transaction.
	fault := errors.New("transaction lookup interrupted")
	broken := NewManager(&dropDB{DB: db, badView: 1, fault: fault}, nil)
	got, err := broken.offlineInputs(chain, addr, third, nil)
	require.ErrorIs(t, err, fault)
	require.Nil(t, got)

	// Stop immediately after the only transaction index miss. The
	// fallback must check for interruption before reading the old fork.
	interrupted := &interruptAfterLookupDB{DB: db, stop: make(chan struct{})}
	last := makeTestBlock(*second.Hash(), 25, 3, makeCoinbaseTx(3, scripts[5], 1000),
		makeSpendTx(disk.TxHash(), 1, scripts[4], 300))
	got, err = NewManager(interrupted, nil).offlineInputs(chain, addr, last, interrupted.stop)
	require.ErrorIs(t, err, errInterruptRequested)
	require.Nil(t, got)
	require.Equal(t, 1, interrupted.views)

	// The final successful lookup may also be interrupted. Do not
	// return a set of scripts that the manager will immediately discard.
	hit := makeTestBlock(*first.Hash(), 26, 2, makeCoinbaseTx(2, scripts[5], 1000),
		makeSpendTx(indexed.TxHash(), 1, scripts[4], 300))
	interrupted = &interruptAfterLookupDB{DB: db, stop: make(chan struct{})}
	got, err = NewManager(interrupted, nil).offlineInputs(chain, addr, hit, interrupted.stop)
	require.ErrorIs(t, err, errInterruptRequested)
	require.Nil(t, got)
	require.Equal(t, 1, interrupted.views)
	got, err = m.offlineInputs(chain, addr, hit, nil)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, scripts[1], got[0].PkScript)
	got, err = m.offlineInputs(chain, addr, first, interrupted.stop)
	require.ErrorIs(t, err, errInterruptRequested)
	require.Nil(t, got)

	// A missing former ancestor must propagate its database error. An
	// invalid output number on a recoverable ancestor is index corruption.
	for _, missing := range []bool{false, true} {
		parent := *second.Hash()
		if missing {
			parent = chainhash.Hash{0xde}
		}
		bad := makeTestBlock(parent, 24, 3, makeCoinbaseTx(3, scripts[5], 1000),
			makeSpendTx(disk.TxHash(), 2, scripts[4], 300))
		got, err := m.offlineInputs(chain, addr, bad, nil)
		require.Nil(t, got)
		var dbErr database.Error
		require.ErrorAs(t, err, &dbErr)
		if missing {
			require.Equal(t, database.ErrBlockNotFound, dbErr.ErrorCode)
		} else {
			require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
		}
	}

	assertIndexerTip(t, db, txi, first.Hash(), 1)
	assertIndexerTip(t, db, addr, first.Hash(), 1)
}

// Substitute the bytes returned by FetchBlock and reclaim them when the
// view ends. All other operations use the regular database.
type offlineBlockDB struct {
	database.DB
	raw []byte
}

type offlineBlockTx struct {
	database.Tx
	raw []byte
}

func (db offlineBlockDB) View(fn func(database.Tx) error) error {
	return db.DB.View(func(tx database.Tx) error {
		raw := bytes.Clone(db.raw)
		defer clear(raw)
		return fn(offlineBlockTx{tx, raw})
	})
}

func (tx offlineBlockTx) FetchBlock(*chainhash.Hash) ([]byte, error) { return tx.raw, nil }

func TestOfflineBlockRead(t *testing.T) {
	db := createIndexersTestDB(t, &chaincfg.ObtcRegTestParams)
	block := makeTestBlock(chainhash.Hash{}, 41, 1, makeCoinbaseTx(1, []byte{0x51}, 10))
	raw, err := block.Bytes()
	require.NoError(t, err)
	empty := makeTestBlock(chainhash.Hash{}, 42, 1)
	emptyRaw, err := empty.Bytes()
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		raw    []byte
		hash   *chainhash.Hash
		height int32
	}{
		{"truncated", raw[:len(raw)-1], block.Hash(), 1},
		{"trailing byte", append(bytes.Clone(raw), 0), block.Hash(), 1},
		{"wrong block", raw, empty.Hash(), 1},
		{"empty block", emptyRaw, empty.Hash(), 1},
		{"genesis", raw, block.Hash(), 0},
		{"negative height", raw, block.Hash(), -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(offlineBlockDB{db, tc.raw}, nil)
			_, err := m.offlineBlock(tc.hash, tc.height)
			var bad database.Error
			require.ErrorAs(t, err, &bad)
			require.Equal(t, database.ErrCorruption, bad.ErrorCode)
		})
	}
	m := NewManager(offlineBlockDB{db, raw}, nil)
	got, err := m.offlineBlock(block.Hash(), 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, got.Height())
	serialized, err := got.Bytes()
	require.NoError(t, err)
	require.Equal(t, raw, serialized)
	require.Equal(t, block.Transactions()[0].Hash(), got.Transactions()[0].Hash())
}

func TestOfflineReadFailurePreservesTip(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	db := createIndexersTestDB(t, params)
	chain, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: params, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
	})
	require.NoError(t, err)
	txi := NewTxIndex(db)
	m := NewManager(db, []Indexer{txi})
	require.NoError(t, m.Init(chain, nil))
	former := makeTestBlock(*params.GenesisHash, 42, 1, makeCoinbaseTx(1, []byte{0x51}, 10))
	storeBlock(t, db, former)
	require.NoError(t, db.Update(func(tx database.Tx) error { return m.ConnectBlock(tx, former, nil) }))
	raw, err := former.Bytes()
	require.NoError(t, err)
	truncated := offlineBlockDB{db, raw[:len(raw)-1]}
	broken := NewManager(truncated, []Indexer{NewTxIndex(truncated)})
	var bad database.Error
	require.ErrorAs(t, broken.Init(chain, nil), &bad)
	require.Equal(t, database.ErrCorruption, bad.ErrorCode)
	assertIndexerTip(t, db, txi, former.Hash(), 1)
	hash := former.Transactions()[0].Hash()
	region, err := txi.TxBlockRegion(hash)
	require.NoError(t, err)
	require.NotNil(t, region)

	// Once the block can be read again, a fresh manager can resume.
	recovered := NewManager(db, []Indexer{NewTxIndex(db)})
	require.NoError(t, recovered.Init(chain, nil))
	assertIndexerTip(t, db, txi, params.GenesisHash, 0)
	region, err = txi.TxBlockRegion(hash)
	require.NoError(t, err)
	require.Nil(t, region)
}
