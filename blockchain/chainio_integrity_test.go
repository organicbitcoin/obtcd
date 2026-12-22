// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"bytes"
	"math"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func encodedDBValue(n uint64) []byte {
	data := make([]byte, serializeSizeVLQ(n))
	putVLQ(data, n)
	return data
}

func TestUTXOValueIntegrity(t *testing.T) {
	valid := []byte{2, 0, 6} // height one, zero amount, empty script
	_, err := deserializeUtxoEntry(valid)
	require.NoError(t, err)
	for name, value := range map[string][]byte{
		"trailing":             append(valid, 1),
		"height overflow":      append(encodedDBValue(1<<32), 0, 6),
		"height wrap":          append(encodedDBValue(1<<33), 0, 6),
		"amount outside range": append(append([]byte{2}, encodedDBValue(compressTxOutAmount(btcutil.MaxSatoshi+1))...), 6),
		"amount overflow":      append(append([]byte{2}, encodedDBValue(10*(1<<55))...), 6),
		"uncompressed key":     append([]byte{2, 0, 4}, bytes.Repeat([]byte{0xff}, 32)...),
		"invalid size":         append([]byte{2, 0}, encodedDBValue(math.MaxUint64)...),
		"oversized length":     append([]byte{2, 0}, encodedDBValue(1<<63)...),
	} {
		t.Run(name, func(t *testing.T) {
			entry, err := deserializeUtxoEntry(value)
			require.Error(t, err)
			require.Nil(t, entry)
			db := syntheticUTXODatabase(t, 0)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return tx.Metadata().Bucket(utxoSetBucketName).Put(make([]byte, 33), value)
			}))
			var rows int
			err = ForEachUTXOInDB(db, func(UTXOSnapshotEntry) error { rows++; return nil })
			var dbErr database.Error
			require.ErrorAs(t, err, &dbErr)
			require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
			require.Zero(t, rows)
		})
	}
}

func TestMissingBlockIndexOnWrite(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	tip := chain.bestChain.Tip()
	for _, name := range [][]byte{blockIndexBucketName, hashIndexBucketName, heightIndexBucketName} {
		t.Run(string(name), func(t *testing.T) {
			tx, err := chain.db.Begin(true)
			require.NoError(t, err)
			defer tx.Rollback()
			require.NoError(t, tx.Metadata().DeleteBucket(name))
			check := func(err error) {
				t.Helper()
				var dbErr database.Error
				require.ErrorAs(t, err, &dbErr)
				require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
			}
			if bytes.Equal(name, blockIndexBucketName) {
				check(dbStoreBlockNode(tx, tip))
				return
			}
			check(dbPutBlockIndex(tx, p.GenesisHash, 1))
			check(dbRemoveBlockIndex(tx, p.GenesisHash, 0))
			if bytes.Equal(name, heightIndexBucketName) {
				h, err := dbFetchHeightByHash(tx, p.GenesisHash)
				require.NoError(t, err)
				require.Zero(t, h)
			} else {
				hash, err := dbFetchHashByHeight(tx, 0)
				require.NoError(t, err)
				require.Equal(t, p.GenesisHash, hash)
			}
		})
	}
	assertBestRecord(t, chain)
}

func TestMissingSpendJournalBucket(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	block := btcutil.NewBlock(p.GenesisBlock)
	spent, err := chain.FetchSpendJournal(block)
	require.NoError(t, err)
	require.Empty(t, spent)
	for _, missing := range []*btcutil.Block{nil, btcutil.NewBlock(&wire.MsgBlock{})} {
		_, err = chain.FetchSpendJournal(missing)
		require.ErrorContains(t, err, "requires a block")
	}
	check := func(err error) {
		t.Helper()
		var dbErr database.Error
		require.ErrorAs(t, err, &dbErr)
		require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
		require.ErrorContains(t, err, "spend journal")
	}
	require.NoError(t, chain.db.Update(func(tx database.Tx) error {
		require.NoError(t, tx.Metadata().DeleteBucket(spendJournalBucketName))
		check(dbPutSpendJournalEntry(tx, block.Hash(), nil))
		check(dbRemoveSpendJournalEntry(tx, block.Hash()))
		check(dbPruneSpendJournalEntry(tx, []chainhash.Hash{*block.Hash()}))
		return nil
	}))
	_, err = chain.FetchSpendJournal(block)
	check(err)
	_, err = reloadChainIndex(chain, chain.db)
	check(err)
}

func TestJournalValueIntegrity(t *testing.T) {
	one := []*wire.MsgTx{{TxIn: []*wire.TxIn{{}}}}
	stxo := SpentTxOut{Amount: btcutil.MaxSatoshi, Height: math.MaxInt32, IsCoinBase: true, PkScript: []byte{0x51}}
	encoded := serializeSpendJournalEntry([]SpentTxOut{stxo})
	got, err := deserializeSpendJournalEntry(encoded, one)
	require.NoError(t, err)
	require.Equal(t, []SpentTxOut{stxo}, got)
	for name, value := range map[string][]byte{
		"trailing":                  append(encoded, 0),
		"additional entry":          append(encoded, encoded...),
		"height overflow":           append(encodedDBValue(1<<33), 0, 6),
		"reserved integer overflow": append(append([]byte{2}, bytes.Repeat([]byte{0xff}, 11)...), 0, 0, 6),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := deserializeSpendJournalEntry(value, one)
			require.Error(t, err)
			require.Nil(t, got)
		})
	}
	_, err = deserializeSpendJournalEntry(encoded, nil)
	require.Error(t, err)
}

func TestStoredVLQIntegrity(t *testing.T) {
	for _, value := range []uint64{0, 127, 128, 16511, math.MaxUint32, math.MaxInt64, math.MaxUint64} {
		data := encodedDBValue(value)
		got, n := deserializeVLQ(append(data, 9))
		require.Equal(t, value, got)
		require.Equal(t, len(data), n)
		for i := 0; i < len(data); i++ {
			_, n := deserializeVLQ(data[:i])
			require.Zero(t, n)
		}
	}
	for _, prefix := range [][]byte{bytes.Repeat([]byte{0xfe}, 10), bytes.Repeat([]byte{0xff}, 11), append(encodedDBValue(math.MaxUint64)[:9], 0xff)} {
		_, n := deserializeVLQ(append(prefix, 0))
		require.Zero(t, n)
	}
}

func TestBestStateValueIntegrity(t *testing.T) {
	for _, state := range []bestChainState{
		{height: math.MaxUint32, workSum: big.NewInt(2)},
		{height: 1, workSum: big.NewInt(2)},
	} {
		encoded := serializeBestChainState(state)
		if state.height == 1 {
			encoded = append(encoded, 0)
		}
		_, err := deserializeBestChainState(encoded)
		require.Error(t, err)
	}
}

func TestStoredOutputRoundTrips(t *testing.T) {
	for _, h := range []int32{0, 1, 63, 64, 127, 128, 1000000, math.MaxInt32} {
		for _, value := range []int64{0, 1, 100, 546, 100000000, btcutil.MaxSatoshi - 1, btcutil.MaxSatoshi} {
			for _, size := range []int{0, 1, 121, 122, 127, 128, 252, 253, 10000} {
				script := bytes.Repeat([]byte{0x51}, size)
				original := &UtxoEntry{blockHeight: h, amount: value, pkScript: script, packedFlags: tfCoinBase}
				data, err := serializeUtxoEntry(original)
				require.NoError(t, err)
				got, err := deserializeUtxoEntry(data)
				require.NoError(t, err)
				require.Equal(t, original, got)
				outputs := []SpentTxOut{
					{Amount: value, Height: h, IsCoinBase: true, PkScript: script},
					{Amount: 1, Height: 0, PkScript: []byte{0x51}},
				}
				journal := serializeSpendJournalEntry(outputs)
				spend := []*wire.MsgTx{{TxIn: []*wire.TxIn{{}, {}}}}
				decoded, err := deserializeSpendJournalEntry(journal, spend)
				require.NoError(t, err)
				require.Equal(t, outputs, decoded)
			}
		}
	}
}

func TestLegacyUTXOValueIntegrity(t *testing.T) {
	valid := []byte{1, 1, 2, 0, 6}
	entries, err := deserializeUtxoEntryV0(valid)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	for _, data := range [][]byte{
		append(valid, 9),
		append(append([]byte{1}, encodedDBValue(1<<32)...), 2, 0, 6),
		append(bytes.Repeat([]byte{0xff}, 11), 0, 1, 2, 0, 6),
		append(append([]byte{1, 1}, bytes.Repeat([]byte{0xff}, 11)...), 2, 0, 6),
	} {
		_, err := deserializeUtxoEntryV0(data)
		require.Error(t, err)
	}
}

type blockRecordTx struct {
	database.Tx
	data []byte
}

func (tx blockRecordTx) FetchBlock(*chainhash.Hash) ([]byte, error) {
	return tx.data, nil
}

// A stale file mapping must not get a different block assigned the requested
// height, even when both branches have a complete record at that height.
func TestBlockReadMatchesIndex(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	active := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 4, 1)
	side := branchBlocks(t, chain, active[0], 3, 2)
	tip := active[3]
	db := chain.db
	chain.db = &replayBlockDB{DB: db, at: *tip.Hash(), replacement: *side[2].Hash()}
	check := func(block *btcutil.Block, err error) {
		t.Helper()
		var dbErr database.Error
		require.ErrorAs(t, err, &dbErr)
		require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
		require.Nil(t, block)
	}
	check(chain.BlockByHeight(tip.Height()))
	check(chain.BlockByHash(tip.Hash()))
	raw, err := tip.Bytes()
	require.NoError(t, err)
	for _, data := range [][]byte{
		append(bytes.Clone(raw), 0),
		raw[:len(raw)-1],
		raw[:blockHdrSize],
		append(bytes.Clone(raw[:blockHdrSize]), 0),
	} {
		check(dbFetchBlockByNode(blockRecordTx{data: data}, chain.bestChain.Tip()))
	}
	_, err = reloadChainIndex(chain, chain.db)
	require.Error(t, err)

	// Fail on the attachment side, before disconnecting any active blocks.
	next, _, err := newBlock(chain, side[2], nil)
	require.NoError(t, err)
	chain.db = &replayBlockDB{DB: db, at: *side[2].Hash(), replacement: *tip.Hash()}
	_, _, err = chain.ProcessBlock(next, BFNone)
	check(nil, err)
	require.Equal(t, *tip.Hash(), chain.BestSnapshot().Hash)
	for _, b := range side {
		assertBranchStatus(t, chain, b, false)
	}
	chain.db = db
	require.NoError(t, chain.ReconsiderBlock(next.Hash()))
	require.Equal(t, *next.Hash(), chain.BestSnapshot().Hash)
	assertBestRecord(t, chain)
}
