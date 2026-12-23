// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Copy both buckets inside the read transaction so comparisons also cover
// the presence of empty buckets and changes to individual source rows.
type upgradeState struct {
	version         []byte
	legacy, current map[string][]byte
}

func readUpgradeState(t *testing.T, db database.DB) upgradeState {
	t.Helper()
	var state upgradeState
	err := db.View(func(tx database.Tx) error {
		meta := tx.Metadata()
		state.version = bytes.Clone(meta.Get(utxoSetVersionKeyName))
		for name, target := range map[string]*map[string][]byte{
			"utxoset": &state.legacy, "utxosetv2": &state.current,
		} {
			bucket := meta.Bucket([]byte(name))
			if bucket == nil {
				continue
			}
			*target = make(map[string][]byte)
			err := bucket.ForEach(func(k, v []byte) error {
				(*target)[string(k)] = bytes.Clone(v)
				return nil
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)
	return state
}

func installUpgradeState(t *testing.T, db database.DB, state upgradeState) {
	t.Helper()
	err := db.Update(func(tx database.Tx) error {
		meta := tx.Metadata()
		for name, rows := range map[string]map[string][]byte{
			"utxoset": state.legacy, "utxosetv2": state.current,
		} {
			key := []byte(name)
			if meta.Bucket(key) != nil {
				if err := meta.DeleteBucket(key); err != nil {
					return err
				}
			}
			if rows == nil {
				continue
			}
			bucket, err := meta.CreateBucket(key)
			if err != nil {
				return err
			}
			for k, v := range rows {
				if err := bucket.Put([]byte(k), v); err != nil {
					return err
				}
			}
		}
		if state.version == nil {
			return meta.Delete(utxoSetVersionKeyName)
		}
		return meta.Put(utxoSetVersionKeyName, state.version)
	})
	require.NoError(t, err)
}

func requireUpgradeError(t *testing.T, b *BlockChain, code database.ErrorCode) {
	t.Helper()
	before := readUpgradeState(t, b.db)
	var err error
	require.NotPanics(t, func() { err = b.maybeUpgradeDbBuckets(nil) })
	var problem database.Error
	require.ErrorAs(t, err, &problem)
	require.Equal(t, code, problem.ErrorCode)
	require.Equal(t, before, readUpgradeState(t, b.db))
}

func TestUTXOUpgradeVersion(t *testing.T) {
	for _, tc := range []struct {
		name      string
		version   []byte
		noCurrent bool
		code      database.ErrorCode
	}{
		{"short", []byte{2}, false, database.ErrCorruption},
		{"empty", []byte{}, false, database.ErrCorruption},
		{"trailing", []byte{2, 0, 0, 0, 1}, false, database.ErrCorruption},
		{"zero", []byte{0, 0, 0, 0}, false, database.ErrCorruption},
		{"newer", []byte{3, 0, 0, 0}, false, database.ErrInvalid},
		{"legacy missing", []byte{1, 0, 0, 0}, false, database.ErrCorruption},
		{"unversioned without source", nil, false, database.ErrCorruption},
		{"all buckets missing", nil, true, database.ErrCorruption},
		{"current missing", []byte{2, 0, 0, 0}, true, database.ErrCorruption},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := newSnapshotChain(t)
			state := upgradeState{version: tc.version}
			if !tc.noCurrent {
				state.current = map[string][]byte{}
			}
			installUpgradeState(t, b.db, state)
			requireUpgradeError(t, b, tc.code)
		})
	}
}

func legacyCoinRow() []byte {
	// Version 1, height 1, coinbase output zero, one satoshi, OP_TRUE.
	return []byte{1, 1, 3, 1, 7, 0x51}
}

func TestUTXOUpgradeRollback(t *testing.T) {
	first, second := chainhash.Hash{1}, chainhash.Hash{2}
	for _, tc := range []struct {
		name       string
		key, value []byte
	}{
		{"short hash", second[:31], legacyCoinRow()},
		{"long hash", append(second[:], 9), legacyCoinRow()},
		{"no unspent outputs", second[:], []byte{1, 1, 0, 0}},
		{"short value", second[:], legacyCoinRow()[:4]},
		{"trailing bytes", second[:], append(legacyCoinRow(), 1)},
		{"destination differs", second[:], legacyCoinRow()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := newSnapshotChain(t)
			state := upgradeState{
				version: []byte{1, 0, 0, 0},
				legacy:  map[string][]byte{string(first[:]): legacyCoinRow(), string(tc.key): tc.value},
				current: map[string][]byte{},
			}
			if tc.name == "destination differs" {
				key := outpointKey(wire.OutPoint{Hash: second})
				state.current[string(*key)] = []byte{3, 11, 7, 0x51}
				recycleOutpointKey(key)
			}
			installUpgradeState(t, b.db, state)
			requireUpgradeError(t, b, database.ErrCorruption)
		})
	}
}

func TestUTXOUpgradeAlreadyInterrupted(t *testing.T) {
	b, _ := newSnapshotChain(t)
	key := chainhash.Hash{1}
	installUpgradeState(t, b.db, upgradeState{legacy: map[string][]byte{
		string(key[:]): legacyCoinRow(),
	}})
	before := readUpgradeState(t, b.db)
	stop := make(chan struct{})
	close(stop)
	require.ErrorIs(t, b.maybeUpgradeDbBuckets(stop), ErrInterruptRequested)
	require.Equal(t, before, readUpgradeState(t, b.db))
}

// Interrupt immediately after deleting one complete source row. The real
// ffldb transaction must commit that row and no part of the next one.
type upgradeStopDB struct {
	database.DB
	stop chan struct{}
}
type upgradeStopTx struct {
	database.Tx
	stop chan struct{}
}
type upgradeBucket = database.Bucket
type upgradeStopBucket struct {
	upgradeBucket
	stop chan struct{}
}
type upgradeStopCursor struct {
	database.Cursor
	stop chan struct{}
}

func (d upgradeStopDB) Update(fn func(database.Tx) error) error {
	return d.DB.Update(func(tx database.Tx) error { return fn(upgradeStopTx{tx, d.stop}) })
}
func (tx upgradeStopTx) Metadata() database.Bucket {
	return upgradeStopBucket{tx.Tx.Metadata(), tx.stop}
}
func (b upgradeStopBucket) Bucket(name []byte) database.Bucket {
	child := b.upgradeBucket.Bucket(name)
	if child != nil && string(name) == "utxoset" {
		return upgradeStopBucket{child, b.stop}
	}
	return child
}
func (b upgradeStopBucket) Cursor() database.Cursor {
	return upgradeStopCursor{b.upgradeBucket.Cursor(), b.stop}
}
func (c upgradeStopCursor) Delete() error {
	if err := c.Cursor.Delete(); err != nil {
		return err
	}
	close(c.stop)
	return nil
}

// restartableUTXODB reopens the same files with fresh database handles
// and leaves the final close to test cleanup.
func restartableUTXODB(t *testing.T, network wire.BitcoinNet) (database.DB, func() database.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state")
	db, err := database.Create(testDbType, path, network)
	require.NoError(t, err)
	t.Cleanup(func() {
		if db != nil {
			require.NoError(t, db.Close())
		}
	})
	reopen := func() database.DB {
		t.Helper()
		require.NoError(t, db.Close())
		db, err = database.Open(testDbType, path, network)
		require.NoError(t, err)
		return db
	}
	return db, reopen
}

func TestUTXOUpgradeRestart(t *testing.T) {
	params := chaincfg.RegressionNetParams
	db, reopen := restartableUTXODB(t, params.Net)
	start := func() *BlockChain {
		t.Helper()
		b, err := New(&Config{DB: db, ChainParams: &params, TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
		require.NoError(t, err)
		return b
	}

	// Build a real chain. Capture its current rows as the byte-for-byte
	// reference, then replace only the UTXO table with the prior format.
	b := start()
	prev, err := b.BlockByHeight(0)
	require.NoError(t, err)
	coins := make(map[chainhash.Hash]int32)
	for h := int32(1); h <= 5; h++ {
		block, _, err := newBlock(b, prev, nil)
		require.NoError(t, err)
		main, orphan, err := b.ProcessBlock(block, BFNone)
		require.NoError(t, err)
		require.True(t, main && !orphan)
		coins[*block.Transactions()[0].Hash()] = h
		prev = block
	}
	require.NoError(t, b.FlushUtxoCache(FlushRequired))
	want := readUpgradeState(t, db)
	require.Len(t, want.current, len(coins))
	legacy := make(map[string][]byte)
	for hash, h := range coins {
		current := want.current[string(hash[:])+"\x00"]
		require.NotEmpty(t, current)
		require.Equal(t, byte(h*2+1), current[0])
		// Both formats share the compressed amount and script suffix.
		legacy[string(hash[:])] = append([]byte{1, byte(h), 3}, current[1:]...)
	}
	installUpgradeState(t, db, upgradeState{legacy: legacy})
	db = reopen()

	stop := make(chan struct{})
	interrupted, err := New(&Config{DB: upgradeStopDB{db, stop}, ChainParams: &params,
		TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20, Interrupt: stop})
	require.ErrorIs(t, err, ErrInterruptRequested)
	require.Nil(t, interrupted)
	db = reopen()
	partial := readUpgradeState(t, db)
	require.Equal(t, []byte{1, 0, 0, 0}, partial.version)
	require.Len(t, partial.legacy, len(coins)-1)
	require.Len(t, partial.current, 1)
	// The checkpoint still names the correct tip, but four out of
	// five outputs have not yet moved to the current bucket.
	readState := func(wantCount int) {
		t.Helper()
		count := 0
		scanErr := ForEachUTXOInDB(db, func(UTXOSnapshotEntry) error {
			count++
			return nil
		})
		verifyErr := db.View(func(tx database.Tx) error {
			return VerifyUTXOCheckpoint(tx, prev.Height(), *prev.Hash())
		})
		require.Equal(t, wantCount, count)
		if wantCount == 0 {
			require.ErrorContains(t, scanErr, "migration")
			require.ErrorContains(t, verifyErr, "migration")
		} else {
			require.NoError(t, scanErr)
			require.NoError(t, verifyErr)
		}
	}
	readState(0)
	for k, value := range partial.current {
		require.Equal(t, want.current[k], value)
		require.NotContains(t, partial.legacy, k[:chainhash.HashSize])
	}

	// The first startup resumes. The second uses the migrated schema.
	for i := 0; i < 2; i++ {
		if i != 0 {
			db = reopen()
		}
		b = start()
		readState(len(coins))
		require.Equal(t, want, readUpgradeState(t, db))
		require.Equal(t, *prev.Hash(), b.BestSnapshot().Hash)
		for hash, h := range coins {
			entry, err := b.FetchUtxoEntry(wire.OutPoint{Hash: hash})
			require.NoError(t, err)
			require.NotNil(t, entry)
			require.Equal(t, h, entry.BlockHeight())
			require.True(t, entry.IsCoinBase())
			require.Equal(t, CalcBlockSubsidy(h, &params), entry.Amount())
			require.Equal(t, []byte{0x51}, entry.PkScript())
		}
	}
}

func TestUTXOUpgradeSparse(t *testing.T) {
	b, _ := newSnapshotChain(t)
	first, second, old := chainhash.Hash{1}, chainhash.Hash{2}, chainhash.Hash{3}
	firstKey, otherKey := string(first[:])+"\x00", string(old[:])+"\x00"
	state := upgradeState{
		version: []byte{1, 0, 0, 0},
		legacy: map[string][]byte{
			// Output zero and output two, with one and two satoshis.
			string(first[:]):  {1, 1, 10, 1, 1, 7, 0x51, 11, 7, 0x52},
			string(second[:]): legacyCoinRow(),
		},
		current: map[string][]byte{
			firstKey: {2, 1, 7, 0x51},
			otherKey: {2, 11, 7, 0x52},
		},
	}
	installUpgradeState(t, b.db, state)
	require.NoError(t, b.maybeUpgradeDbBuckets(nil))
	state.current[string(first[:])+"\x02"] = []byte{2, 11, 7, 0x52}
	state.current[string(second[:])+"\x00"] = []byte{3, 1, 7, 0x51}
	require.Equal(t, upgradeState{version: []byte{2, 0, 0, 0}, current: state.current}, readUpgradeState(t, b.db))
}

// Fail the transaction that publishes the version marker. Its source
// bucket deletion must also roll back and the next startup must finish.
type upgradeFailDB struct {
	database.DB
	err error
}

func (d upgradeFailDB) Update(fn func(database.Tx) error) error {
	return d.DB.Update(func(tx database.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		if tx.Metadata().Bucket([]byte("utxoset")) == nil {
			return d.err
		}
		return nil
	})
}

func TestUTXOUpgradeFinishRetry(t *testing.T) {
	b, _ := newSnapshotChain(t)
	stop := errors.New("final update failed")
	db := b.db
	key := chainhash.Hash{5}
	installUpgradeState(t, db, upgradeState{legacy: map[string][]byte{string(key[:]): legacyCoinRow()}})
	b.db = upgradeFailDB{db, stop}
	require.ErrorIs(t, b.maybeUpgradeDbBuckets(nil), stop)
	partial := readUpgradeState(t, db)
	require.NotNil(t, partial.legacy)
	require.Empty(t, partial.legacy)
	require.Len(t, partial.current, 1)
	require.Equal(t, []byte{1, 0, 0, 0}, partial.version)

	b.db = db
	require.NoError(t, b.maybeUpgradeDbBuckets(nil))
	require.Equal(t, upgradeState{version: []byte{2, 0, 0, 0}, current: partial.current}, readUpgradeState(t, db))
}

// Record the number of source transactions left after each committed
// batch, including the final transaction that removes the source bucket.
type upgradeProgressDB struct {
	database.DB
	remaining []int
}

func (d *upgradeProgressDB) Update(fn func(database.Tx) error) error {
	if err := d.DB.Update(fn); err != nil {
		return err
	}
	return d.View(func(tx database.Tx) error {
		old := tx.Metadata().Bucket([]byte("utxoset"))
		n := -1
		if old != nil {
			n = 0
			if err := old.ForEach(func(_, _ []byte) error { n++; return nil }); err != nil {
				return err
			}
		}
		d.remaining = append(d.remaining, n)
		return nil
	})
}

func TestUTXOUpgradeBatches(t *testing.T) {
	// At 4096 outputs per record, 49 transactions straddle the 200000
	// output threshold. Never split the last transaction in a batch.
	const outputs = 4096
	const records = 50
	const bitmapBytes = outputs / 8
	encoded := append([]byte{1, 1}, encodedDBValue(bitmapBytes<<3|6)...)
	encoded = append(encoded, bytes.Repeat([]byte{0xff}, bitmapBytes-1)...)
	encoded = append(encoded, 0x3f) // output 0 and 1 are encoded in the header
	encoded = append(encoded, bytes.Repeat([]byte{1, 7, 0x51}, outputs)...)

	b, _ := newSnapshotChain(t)
	old := make(map[string][]byte, records)
	for i := range records {
		hash := chainhash.Hash{byte(i + 1)}
		old[string(hash[:])] = encoded
	}
	installUpgradeState(t, b.db, upgradeState{legacy: old})
	db := &upgradeProgressDB{DB: b.db}
	require.NoError(t, upgradeUtxoSetToV2(db, nil))
	require.Equal(t, []int{1, 0, -1}, db.remaining)
	count := 0
	err := db.View(func(tx database.Tx) error {
		rows := tx.Metadata().Bucket(utxoSetBucketName)
		if rows == nil {
			return errors.New("missing upgraded table")
		}
		return rows.ForEach(func(k, v []byte) error {
			if !bytes.Equal(v, []byte{2, 1, 7, 0x51}) {
				return errors.New("wrong upgraded output")
			}
			// The on-disk keys sort transaction hashes and output
			// indexes in increasing order.
			expected := outpointKey(wire.OutPoint{Hash: chainhash.Hash{byte(count/outputs + 1)}, Index: uint32(count % outputs)})
			ok := bytes.Equal(k, *expected)
			recycleOutpointKey(expected)
			if !ok {
				return errors.New("unexpected outpoint order")
			}
			count++
			return nil
		})
	})
	require.NoError(t, err, "after %d outputs", count)
	require.Equal(t, records*outputs, count)
}

func TestUTXOSnapshotRequiresCompletedMigration(t *testing.T) {
	chain, _ := newSnapshotChain(t)
	blocks, _ := buildOBTCBlocks(t, chain, 2)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	tip := blocks[len(blocks)-1]
	current := readUpgradeState(t, chain.db)
	require.NotEmpty(t, current.current)
	for _, tc := range []struct {
		name    string
		version []byte
		code    database.ErrorCode
	}{
		{"unversioned node", nil, database.ErrInvalid},
		{"awaiting publication", []byte{1, 0, 0, 0}, database.ErrInvalid},
		{"newer database", []byte{3, 0, 0, 0}, database.ErrInvalid},
		{"incomplete version", []byte{2}, database.ErrCorruption},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := upgradeState{version: tc.version, current: current.current}
			installUpgradeState(t, chain.db, state)
			defer installUpgradeState(t, chain.db, current)
			scanErr := ForEachUTXOInDB(chain.db, func(UTXOSnapshotEntry) error {
				t.Fatal("output visited before schema check")
				return nil
			})
			verifyErr := chain.db.View(func(tx database.Tx) error {
				return VerifyUTXOCheckpoint(tx, tip.Height(), *tip.Hash())
			})
			for _, err := range []error{scanErr, verifyErr} {
				var dbErr database.Error
				require.ErrorAs(t, err, &dbErr)
				require.Equal(t, tc.code, dbErr.ErrorCode)
			}
			require.Equal(t, state, readUpgradeState(t, chain.db))
		})
	}
	count := 0
	require.NoError(t, ForEachUTXOInDB(chain.db, func(UTXOSnapshotEntry) error { count++; return nil }))
	require.Equal(t, len(current.current), count)
}

func TestUTXOUpgradeWaitingForWriter(t *testing.T) {
	for _, stage := range []string{"initial row", "empty source", "publish version"} {
		t.Run(stage, func(t *testing.T) {
			chain, _ := newSnapshotChain(t)
			hash := chainhash.Hash{0x41}
			state := upgradeState{legacy: map[string][]byte{}}
			switch stage {
			case "initial row":
				state.legacy[string(hash[:])] = legacyCoinRow()
			case "publish version":
				state.version = []byte{1, 0, 0, 0}
				state.current = map[string][]byte{string(hash[:]) + "\x00": {3, 1, 7, 0x51}}
			}
			installUpgradeState(t, chain.db, state)
			stop := make(chan struct{})
			aborted := stopRecoveryDB{DB: chain.db, stop: stop, onWrite: true}
			require.ErrorIs(t, upgradeUtxoSetToV2(aborted, stop), ErrInterruptRequested)
			require.Equal(t, state, readUpgradeState(t, chain.db))
			require.NoError(t, chain.maybeUpgradeDbBuckets(nil))
			after := readUpgradeState(t, chain.db)
			require.Nil(t, after.legacy)
			require.Equal(t, []byte{2, 0, 0, 0}, after.version)
			if stage == "empty source" {
				require.Empty(t, after.current)
			} else {
				require.Equal(t, map[string][]byte{string(hash[:]) + "\x00": {3, 1, 7, 0x51}}, after.current)
			}
		})
	}
}
