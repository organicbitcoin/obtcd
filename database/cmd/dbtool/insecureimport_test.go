// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"testing"
	"testing/iotest"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btclog"
	"github.com/stretchr/testify/require"
)

func TestDBToolRecordFraming(t *testing.T) {
	network := chaincfg.RegressionNetParams.Net
	first, _, a, _ := dbToolBlocks(t)
	for _, r := range []io.Reader{iotest.OneByteReader(bytes.NewReader(a)), iotest.DataErrReader(bytes.NewReader(a))} {
		block, err := readBlock(r, network)
		require.NoError(t, err)
		require.Equal(t, first.Hash(), block.Hash())
		block, err = readBlock(r, network)
		require.NoError(t, err)
		require.Nil(t, block)
	}
	for i := 1; i < len(a); i++ {
		block, err := readBlock(bytes.NewReader(a[:i]), network)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF, "cut %d", i)
		require.Nil(t, block)
	}
	fault := errors.New("source failed")
	for _, i := range []int{0, 4, 8, len(a) - 1} {
		r := io.MultiReader(bytes.NewReader(a[:i]), iotest.ErrReader(fault))
		_, err := readBlock(r, network)
		require.ErrorIs(t, err, fault)
	}
	over := bytes.Clone(a[:8])
	binary.LittleEndian.PutUint32(over[4:], wire.MaxBlockPayload+1)
	for _, v := range [][]byte{
		over, dbToolRecord(network, nil), dbToolRecord(network, []byte{0}),
		dbToolRecord(network, append(bytes.Clone(a[8:]), 0)), dbToolRecord(wire.MainNet, a[8:]),
	} {
		_, err := readBlock(bytes.NewReader(v), network)
		require.Error(t, err)
	}
}

type importTx struct {
	database.Tx
	has   func(*chainhash.Hash) (bool, error)
	store func(*btcutil.Block) error
}

func (tx importTx) HasBlock(h *chainhash.Hash) (bool, error) { return tx.has(h) }
func (tx importTx) StoreBlock(b *btcutil.Block) error        { return tx.store(b) }

type importDB struct {
	database.DB
	update   func(func(database.Tx) error) error
	closes   int
	closeErr error
}

func (db *importDB) Update(fn func(database.Tx) error) error { return db.update(fn) }
func (db *importDB) Close() error                            { db.closes++; return db.closeErr }

func TestDBToolImportResults(t *testing.T) {
	first, second, _, b := dbToolBlocks(t)
	network := chaincfg.RegressionNetParams.Net
	fault := errors.New("update failed")
	syncErr := errors.New("close failed")
	for _, stage := range []string{"open", "lookup", "parent", "missing", "store", "commit", "close", "duplicate", "success"} {
		t.Run(stage, func(t *testing.T) {
			cmd := importCmd{cfg: &config{log: btclog.Disabled}}
			input := bytes.NewReader(b)
			stores := 0
			tx := importTx{
				has: func(h *chainhash.Hash) (bool, error) {
					switch *h {
					case *second.Hash():
						if stage == "lookup" {
							return false, fault
						}
						return stage == "duplicate", nil
					case *first.Hash():
						if stage == "parent" {
							return false, fault
						}
						return stage != "missing", nil
					}
					t.Fatal("unexpected hash")
					return false, nil
				},
				store: func(block *btcutil.Block) error {
					require.Equal(t, second.Hash(), block.Hash())
					stores++
					if stage == "store" {
						return fault
					}
					return nil
				},
			}
			db := &importDB{update: func(fn func(database.Tx) error) error {
				if err := fn(tx); err != nil {
					return err
				}
				if stage == "commit" {
					return fault
				}
				return nil
			}}
			if stage != "success" && stage != "duplicate" {
				db.closeErr = syncErr
			}
			stats, err := cmd.importBlocks(context.Background(), input, network, func() (database.DB, error) {
				if stage == "open" {
					return nil, fault
				}
				return db, nil
			})
			if stage == "open" {
				require.ErrorIs(t, err, fault)
				require.Zero(t, db.closes)
				return
			}
			require.Equal(t, 1, db.closes)
			if db.closeErr != nil {
				require.ErrorIs(t, err, syncErr)
			} else {
				require.NoError(t, err)
			}
			switch stage {
			case "success", "close":
				require.Equal(t, importStats{processed: 1, imported: 1}, stats)
			case "duplicate":
				require.Equal(t, importStats{processed: 1}, stats)
				require.Zero(t, stores)
			case "missing":
				require.ErrorContains(t, err, "missing parent")
				require.Zero(t, stats)
			default:
				require.ErrorIs(t, err, fault)
				require.Zero(t, stats, "a failed commit must not count as a stored record")
			}
		})
	}
}

func TestDBToolStopsAtFailedRecord(t *testing.T) {
	_, _, a, b := dbToolBlocks(t)
	cfg := config{log: btclog.Disabled}
	cmd := importCmd{cfg: &cfg}
	fault := errors.New("write")
	db := &importDB{update: func(func(database.Tx) error) error { return fault }}
	r := bytes.NewReader(bytes.Join([][]byte{a, b}, nil))
	stats, err := cmd.importBlocks(context.Background(), r, chaincfg.RegressionNetParams.Net, func() (database.DB, error) { return db, nil })
	require.ErrorIs(t, err, fault)
	require.Zero(t, stats)
	require.Equal(t, 1, db.closes)
	require.Equal(t, len(b), r.Len())
}

type closeReader struct {
	io.Reader
	close func() error
}

func (r closeReader) Close() error { return r.close() }

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

func TestDBToolImportCancellation(t *testing.T) {
	_, _, a, _ := dbToolBlocks(t)
	streamErr := errors.New("input close failed")
	network := chaincfg.RegressionNetParams.Net
	cmd := &importCmd{cfg: &config{log: btclog.Disabled}}
	for _, stage := range []string{"start", "read", "open", "commit"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if stage == "start" {
				cancel()
			}
			src := bytes.NewReader(a)
			input := readFunc(func(p []byte) (int, error) {
				n, err := src.Read(p)
				if src.Len() == 0 && stage == "read" {
					cancel()
				}
				return n, err
			})
			commits := 0
			db := &importDB{update: func(fn func(database.Tx) error) error {
				tx := importTx{has: func(*chainhash.Hash) (bool, error) { return false, nil },
					store: func(*btcutil.Block) error {
						commits++
						if stage == "commit" {
							cancel()
						}
						return nil
					}}
				return fn(tx)
			}}
			stats, err := cmd.importBlocks(ctx, input, network, func() (database.DB, error) {
				if stage == "open" {
					cancel()
				}
				return db, nil
			})
			require.ErrorIs(t, err, context.Canceled)
			if stage == "commit" {
				require.Equal(t, 1, commits)
				require.Equal(t, importStats{processed: 1, imported: 1}, stats)
			} else {
				require.Zero(t, stats)
				require.Zero(t, commits)
			}
			if stage == "start" || stage == "read" {
				require.Zero(t, db.closes)
			} else {
				require.Equal(t, 1, db.closes)
			}
		})
	}
	for _, withRecord := range []bool{false, true} {
		t.Run(fmt.Sprintf("blocked pipe after record=%t", withRecord), func(t *testing.T) {
			cfg := config{DataDir: t.TempDir(), RegressionTest: true, DbType: "ffldb", log: btclog.Disabled}
			target, err := cfg.target()
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reader, writer := io.Pipe()
			defer writer.Close()
			blocked := make(chan struct{})
			stream := closeReader{Reader: readFunc(func(p []byte) (int, error) { close(blocked); return reader.Read(p) }), close: func() error {
				_ = reader.Close()
				return streamErr
			}}
			if withRecord {
				stream.Reader = io.MultiReader(bytes.NewReader(a), stream.Reader)
			}
			done := make(chan error, 1)
			go func() { _, err := cmd.importStream(ctx, stream, target); done <- err }()
			select {
			case <-blocked:
			case <-time.After(5 * time.Second):
				t.Fatal("never reached pipe")
			}
			cancel()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
				require.ErrorIs(t, err, streamErr)
			case <-time.After(5 * time.Second):
				t.Fatal("import left a blocked reader")
			}
			if !withRecord {
				require.NoDirExists(t, target.path)
				return
			}
			db, err := target.open(false)
			require.NoError(t, err)
			defer func() { require.NoError(t, db.Close()) }()
			require.NoError(t, db.View(func(tx database.Tx) error {
				_, err := tx.FetchBlock(chaincfg.RegressionNetParams.GenesisHash)
				return err
			}))
		})
	}
	t.Run("input close", func(t *testing.T) {
		_, err := cmd.importStream(context.Background(), closeReader{bytes.NewReader(nil), func() error { return streamErr }}, dbTarget{})
		require.ErrorIs(t, err, streamErr)
	})
}
