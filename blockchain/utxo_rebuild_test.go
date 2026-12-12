// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

func syntheticUTXODatabase(t testing.TB, n int) database.DB {
	t.Helper()
	db, err := database.Create(testDbType, filepath.Join(t.TempDir(), "index-source"), wire.TestNet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	err = db.Update(func(tx database.Tx) error {
		b, err := tx.Metadata().CreateBucket(utxoSetBucketName)
		if err != nil {
			return err
		}
		for i := 0; i < n; i++ {
			op := wire.OutPoint{Index: uint32(i)}
			out := &wire.TxOut{Value: int64(i + 1), PkScript: make([]byte, 34)}
			if err := dbPutUtxoEntry(b, op, NewUtxoEntry(out, 1, false)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestSimultaneousColdUTXOLookups(t *testing.T) {
	db := syntheticUTXODatabase(t, 1)
	cache := newUtxoCache(db, 1<<20)
	op := wire.OutPoint{}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			entries, err := cache.fetchEntries([]wire.OutPoint{op, op, {Index: 2}})
			if err != nil || len(entries) != 3 || entries[0] == nil || entries[0].Amount() != 1 || entries[1] == nil || entries[1].Amount() != 1 || entries[2] != nil {
				t.Errorf("unexpected lookup %v %v", entries, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	entry, ok := cache.cachedEntries.get(op)
	if !ok || cache.totalEntryMemory != entry.memoryUsage() || cache.cachedEntries.length() != 2 {
		t.Fatalf("duplicate cache fill: bytes=%d want %d", cache.totalEntryMemory, entry.memoryUsage())
	}
}

func BenchmarkRebuildUTXOScan(b *testing.B) {
	for _, size := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("%d", size), func(b *testing.B) {
			chain := &BlockChain{db: syntheticUTXODatabase(b, size)}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				count := 0
				err := chain.ForEachUTXOWithAmount(func(op wire.OutPoint, h int32, amount int64) error {
					if int64(op.Index)+1 != amount || h != 1 {
						return fmt.Errorf("incorrect amount or height for %s", op)
					}
					count++
					return nil
				})
				if err != nil || count != size {
					b.Fatalf("count=%d error=%v", count, err)
				}
			}
		})
	}
}

func TestMissingUTXORecoveryPoint(t *testing.T) {
	db := syntheticUTXODatabase(t, 0)
	if err := db.Update(func(tx database.Tx) error { return dbPutUtxoStateConsistency(tx, &chainhash.Hash{0xab}) }); err != nil {
		t.Fatal(err)
	}
	chain := &BlockChain{utxoCache: newUtxoCache(db, 1<<20), index: &blockIndex{}}
	if err := chain.InitConsistentState(&blockNode{}, nil); err == nil {
		t.Fatal("missing recovery point must return an error")
	}
}
func TestRebuildRejectsMalformedUTXOs(t *testing.T) {
	for name, data := range map[string]struct{ key, value []byte }{
		"short":        {[]byte{1}, []byte{1}},
		"unterminated": {append(make([]byte, 32), 0x80), []byte{1}},
		"trailing":     {make([]byte, 34), []byte{1}},
		"overflow":     {append(make([]byte, 32), 0xff, 0xff, 0xff, 0xff, 0), []byte{1}},
		"value":        {make([]byte, 33), []byte{1}},
	} {
		t.Run(name, func(t *testing.T) {
			db := syntheticUTXODatabase(t, 0)
			if err := db.Update(func(tx database.Tx) error { return tx.Metadata().Bucket(utxoSetBucketName).Put(data.key, data.value) }); err != nil {
				t.Fatal(err)
			}
			b := &BlockChain{db: db}
			err := b.ForEachUTXOWithAmount(func(wire.OutPoint, int32, int64) error { t.Fatal("corrupt row delivered"); return nil })
			if e, ok := err.(database.Error); !ok || e.ErrorCode != database.ErrCorruption {
				t.Fatalf("expected corruption, got %v", err)
			}
		})
	}
}
