// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type baseBucket = database.Bucket

type headerBucket struct {
	baseBucket
	keys    [][]byte
	err     error
	missing bool
}

func (b *headerBucket) Bucket(name []byte) database.Bucket {
	if b.missing || string(name) != "ffldb-blockidx" {
		return nil
	}
	return b
}

func (b *headerBucket) ForEach(fn func([]byte, []byte) error) error {
	// Simulate a database cursor that reuses its key buffer.
	var buf [chainhash.HashSize]byte
	for _, k := range b.keys {
		copy(buf[:], k)
		if err := fn(buf[:len(k)], nil); err != nil {
			return err
		}
	}
	return b.err
}

type headerTx struct {
	database.Tx
	index   headerBucket
	data    map[chainhash.Hash][]byte
	sizes   []int
	single  int
	failAt  int
	failure error
	short   bool
}

func (tx *headerTx) Metadata() database.Bucket { return &tx.index }
func (tx *headerTx) FetchBlockHeader(h *chainhash.Hash) ([]byte, error) {
	tx.single++
	if tx.single == tx.failAt {
		return nil, tx.failure
	}
	return tx.data[*h], nil
}
func (tx *headerTx) FetchBlockHeaders(hashes []chainhash.Hash) ([][]byte, error) {
	tx.sizes = append(tx.sizes, len(hashes))
	if len(tx.sizes) == tx.failAt {
		return nil, tx.failure
	}
	if tx.short {
		hashes = hashes[:len(hashes)-1]
	}
	result := make([][]byte, len(hashes))
	for i, h := range hashes {
		result[i] = tx.data[h]
	}
	return result, nil
}
func newHeaderTx(n int) *headerTx {
	tx := &headerTx{data: make(map[chainhash.Hash][]byte)}
	for i := range n {
		raw := make([]byte, wire.MaxBlockHeaderPayload)
		binary.LittleEndian.PutUint32(raw, uint32(i))
		hash := chainhash.DoubleHashH(raw)
		tx.index.keys = append(tx.index.keys, hash[:])
		tx.data[hash] = raw
	}
	return tx
}

func TestDBToolHeaderBatches(t *testing.T) {
	for _, n := range []int{0, 1, headerBatchSize - 1, headerBatchSize, headerBatchSize + 1, 2 * headerBatchSize, 2*headerBatchSize + 3} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			tx := newHeaderTx(n)
			got, err := loadHeaders(tx, false)
			require.NoError(t, err)
			require.Equal(t, n, got)
			require.Equal(t, n, tx.single)
			require.Empty(t, tx.sizes)
			got, err = loadHeaders(tx, true)
			require.NoError(t, err)
			require.Equal(t, n, got)
			require.Equal(t, n, tx.single)
			var want []int
			for remaining := n; remaining > 0; remaining -= headerBatchSize {
				want = append(want, min(remaining, headerBatchSize))
			}
			require.Equal(t, want, tx.sizes)
		})
	}
}

func TestDBToolHeaderFailures(t *testing.T) {
	fault := errors.New("read error")
	for _, bulk := range []bool{false, true} {
		for _, tc := range []struct {
			name  string
			setup func(*headerTx)
			cause bool
		}{
			{"missing bucket", func(tx *headerTx) { tx.index.missing = true }, false},
			{"cursor", func(tx *headerTx) { tx.index.err = fault }, true},
			{"invalid key", func(tx *headerTx) { tx.index.keys[1] = []byte{1} }, false},
			{"short header", func(tx *headerTx) { tx.data[chainhash.Hash(tx.index.keys[1])] = []byte{1} }, false},
			{"hash mismatch", func(tx *headerTx) { tx.data[chainhash.Hash(tx.index.keys[1])][0]++ }, false},
			{"fetch", func(tx *headerTx) { tx.failAt = 1; tx.failure = fault }, true},
		} {
			t.Run(fmt.Sprintf("%s bulk=%t", tc.name, bulk), func(t *testing.T) {
				tx := newHeaderTx(3)
				tc.setup(tx)
				got, err := loadHeaders(tx, bulk)
				require.Error(t, err)
				require.Zero(t, got)
				if tc.cause {
					require.ErrorIs(t, err, fault)
				}
			})
		}
	}
	t.Run("short batch", func(t *testing.T) {
		tx := newHeaderTx(3)
		tx.short = true
		got, err := loadHeaders(tx, true)
		require.ErrorContains(t, err, "got 2 headers")
		require.Zero(t, got)
	})
	for _, n := range []int{headerBatchSize + 1, 2 * headerBatchSize} {
		t.Run(fmt.Sprintf("second batch %d", n), func(t *testing.T) {
			tx := newHeaderTx(n)
			tx.failAt = 2
			tx.failure = fault
			got, err := loadHeaders(tx, true)
			require.ErrorIs(t, err, fault)
			require.Zero(t, got)
			require.Len(t, tx.sizes, 2)
		})
	}
}
