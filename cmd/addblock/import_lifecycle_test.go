// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func waitForImport(t *testing.T, done <-chan *importResults) *importResults {
	t.Helper()
	select {
	case result := <-done:
		require.NotNil(t, result)
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("import did not finish")
		return nil
	}
}

// Hold the final flush open so completion cannot race the assertion.
type flushGate struct {
	database.DB
	entered chan struct{}
	release chan struct{}
	failure error
}

func (g *flushGate) Update(f func(database.Tx) error) error {
	if g.entered == nil {
		return g.DB.Update(f)
	}
	close(g.entered)
	<-g.release
	if g.failure != nil {
		return g.failure
	}
	return g.DB.Update(f)
}

func TestImportCompletionWaitsForFlush(t *testing.T) {
	for _, test := range []string{"empty", "read", "decode", "flush", "read-and-flush", "decode-and-flush"} {
		t.Run(test, func(t *testing.T) {
			addBlockTestConfig(t)
			raw := importFrame([]byte{1})
			var data []byte
			switch test {
			case "read", "read-and-flush":
				data = raw[:2]
			case "decode", "decode-and-flush":
				data = raw
			}
			db := &flushGate{DB: importDB(t), release: make(chan struct{})}
			bi, err := newBlockImporter(db, bytes.NewReader(data))
			require.NoError(t, err)
			db.entered = make(chan struct{})
			if test == "flush" || test == "read-and-flush" || test == "decode-and-flush" {
				db.failure = errors.New("flush failure")
			}
			release := sync.OnceFunc(func() { close(db.release) })
			t.Cleanup(release)
			ch := bi.Import()
			select {
			case <-db.entered:
			case <-ch:
				release()
				t.Fatal("result published before flush")
			case <-time.After(5 * time.Second):
				t.Fatal("missed flush")
			}
			select {
			case <-ch:
				t.Fatal("result published during flush")
			default:
			}
			release()
			result := waitForImport(t, ch)
			if db.failure != nil {
				require.ErrorIs(t, result.err, db.failure)
			}
			switch test {
			case "empty":
				require.NoError(t, result.err)
			case "read", "read-and-flush":
				require.ErrorIs(t, result.err, io.ErrUnexpectedEOF)
				require.ErrorContains(t, result.err, "reading")
			case "decode", "decode-and-flush":
				require.ErrorIs(t, result.err, io.ErrUnexpectedEOF)
			}
			require.Zero(t, result.blocksImported)
			select {
			case _, open := <-ch:
				require.False(t, open)
			case <-time.After(time.Second):
				t.Fatal("results left open")
			}
		})
	}
}

func TestImportRecordOrder(t *testing.T) {
	for _, name := range []string{"complete", "duplicate", "truncated-tail", "bad-record-first", "bad-record-middle", "no-parent", "full-queue", "read-after-decode"} {
		t.Run(name, func(t *testing.T) {
			addBlockTestConfig(t)
			a, b := importFrame(importBytes(t, block1Hex)), importFrame(importBytes(t, block2Hex))
			bad := importFrame([]byte{1})
			records := [][]byte{a, b}
			var wantErr bool
			count, added := int64(2), int64(2)
			switch name {
			case "duplicate":
				records = [][]byte{a, a, b, b}
				count = 4
			case "truncated-tail":
				records = append(records, a[:2])
				wantErr = true
			case "bad-record-first":
				records = [][]byte{bad, a}
				count, added, wantErr = 1, 0, true
			case "bad-record-middle":
				records = [][]byte{a, bad, b}
				added, wantErr = 1, true
			case "no-parent":
				records = [][]byte{b}
				count, added, wantErr = 1, 0, true
			case "full-queue":
				records = [][]byte{bad, a, b, a, b, a, b}
				count, added, wantErr = 1, 0, true
			case "read-after-decode":
				records = [][]byte{bad, a[:2]}
				count, added, wantErr = 1, 0, true
			}
			db := importDB(t)
			bi, err := newBlockImporter(db, bytes.NewReader(bytes.Join(records, nil)))
			require.NoError(t, err)
			got := waitForImport(t, bi.Import())
			if wantErr {
				require.Error(t, got.err)
			} else {
				require.NoError(t, got.err)
			}
			if name == "truncated-tail" {
				require.ErrorIs(t, got.err, io.ErrUnexpectedEOF)
				require.ErrorContains(t, got.err, "reading")
			}
			if name == "read-after-decode" {
				require.ErrorIs(t, got.err, io.ErrUnexpectedEOF)
				require.NotContains(t, got.err.Error(), "reading")
			}
			require.Equal(t, count, got.blocksProcessed)
			require.Equal(t, added, got.blocksImported)
			require.Equal(t, added, int64(bi.chain.BestSnapshot().Height))
			require.Equal(t, added, bi.lastHeight)
		})
	}
}

func TestImportResume(t *testing.T) {
	for _, index := range []string{"none", "transaction", "address", "both"} {
		t.Run(index, func(t *testing.T) {
			addBlockTestConfig(t)
			cfg.TxIndex = index == "transaction" || index == "both"
			cfg.AddrIndex = index == "address" || index == "both"
			first, second := decodeBlockHex(t, block1Hex), decodeBlockHex(t, block2Hex)
			a := importFrame(importBytes(t, block1Hex))
			b := importFrame(importBytes(t, block2Hex))
			db, err := loadBlockDB()
			require.NoError(t, err)
			func() {
				defer db.Close()
				bi, err := newBlockImporter(db, bytes.NewReader(bytes.Join([][]byte{a, b[:10]}, nil)))
				require.NoError(t, err)
				got := waitForImport(t, bi.Import())
				require.ErrorIs(t, got.err, io.ErrUnexpectedEOF)
				require.EqualValues(t, 1, got.blocksImported)
				require.Equal(t, *first.Hash(), bi.chain.BestSnapshot().Hash)
			}()
			reopened := importDB(t)
			retry, err := newBlockImporter(reopened, bytes.NewReader(bytes.Join([][]byte{a, b, b}, nil)))
			require.NoError(t, err)
			require.Equal(t, *first.Hash(), retry.chain.BestSnapshot().Hash)
			entry, err := retry.chain.FetchUtxoEntry(wire.OutPoint{Hash: *first.Transactions()[0].Hash()})
			require.NoError(t, err)
			require.NotNil(t, entry)
			require.Equal(t, first.MsgBlock().Transactions[0].TxOut[0].Value, entry.Amount())
			got := waitForImport(t, retry.Import())
			require.NoError(t, got.err)
			require.EqualValues(t, 3, got.blocksProcessed)
			require.EqualValues(t, 1, got.blocksImported)
			require.EqualValues(t, 2, retry.lastHeight)
			require.Equal(t, *second.Hash(), retry.chain.BestSnapshot().Hash)
			if index != "none" {
				require.True(t, cfg.TxIndex)
				txIndex := indexers.NewTxIndex(reopened)
				for _, block := range []*btcutil.Block{first, second} {
					region, err := txIndex.TxBlockRegion(block.Transactions()[0].Hash())
					require.NoError(t, err)
					require.NotNil(t, region)
					require.Equal(t, *block.Hash(), *region.Hash)
					if cfg.AddrIndex {
						script := block.MsgBlock().Transactions[0].TxOut[0].PkScript
						_, addresses, _, err := txscript.ExtractPkScriptAddrs(script, activeNetParams)
						require.NoError(t, err)
						require.Len(t, addresses, 1)
						addrIndex := indexers.NewAddrIndex(reopened, activeNetParams)
						entries, skipped, err := addrIndex.TxRegionsForAddress(nil, addresses[0], 0, 2, false)
						require.NoError(t, err)
						require.Zero(t, skipped)
						require.Equal(t, []database.BlockRegion{*region}, entries)
					}
				}
			}
		})
	}
}

func TestImportReadFailure(t *testing.T) {
	addBlockTestConfig(t)
	inputErr := errors.New("source interrupted")
	first := bytes.NewReader(importFrame(importBytes(t, block1Hex)))
	reader := io.MultiReader(first, iotest.ErrReader(inputErr))
	bi, err := newBlockImporter(importDB(t), reader)
	require.NoError(t, err)
	result := waitForImport(t, bi.Import())
	require.ErrorIs(t, result.err, inputErr)
	require.EqualValues(t, 1, result.blocksProcessed)
	require.EqualValues(t, 1, result.blocksImported)
	require.EqualValues(t, 1, bi.chain.BestSnapshot().Height)
}

// A producer may leave its pipe open between records. A bad record must
// terminate the import even when the producer never sends the next header.
func TestImportOpenPipe(t *testing.T) {
	for _, kind := range []string{"io", "os"} {
		t.Run(kind, func(t *testing.T) {
			addBlockTestConfig(t)
			var reader io.ReadCloser
			var writer io.WriteCloser
			if kind == "io" {
				reader, writer = io.Pipe()
			} else {
				var err error
				reader, writer, err = os.Pipe()
				require.NoError(t, err)
			}
			defer reader.Close()
			defer writer.Close()
			bi, err := newBlockImporter(importDB(t), reader)
			require.NoError(t, err)
			done := bi.Import()
			records := append(importFrame(importBytes(t, block1Hex)), importFrame([]byte{1})...)
			_, err = writer.Write(records)
			require.NoError(t, err)
			select {
			case got := <-done:
				require.ErrorIs(t, got.err, io.ErrUnexpectedEOF)
				require.EqualValues(t, 2, got.blocksProcessed)
				require.EqualValues(t, 1, got.blocksImported)
			case <-time.After(3 * time.Second):
				writer.Close()
				waitForImport(t, done)
				t.Fatal("import waited for an additional pipe record after a decoding error")
			}
		})
	}
}
