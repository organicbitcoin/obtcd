// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func importFrame(data []byte) []byte {
	b := binary.LittleEndian.AppendUint32(nil, uint32(activeNetParams.Net))
	b = binary.LittleEndian.AppendUint32(b, uint32(len(data)))
	return append(b, data...)
}

func importBytes(t *testing.T, text string) []byte {
	t.Helper()
	raw, err := decodeBlockHex(t, text).Bytes()
	require.NoError(t, err)
	return raw
}

func importDB(t *testing.T) database.DB {
	t.Helper()
	db, err := loadBlockDB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

func TestImportFrameBoundaries(t *testing.T) {
	addBlockTestConfig(t)
	record := importFrame([]byte{1, 2, 3})
	wrongNet := bytes.Clone(record)
	binary.LittleEndian.PutUint32(wrongNet, uint32(wire.MainNet))
	tooLong := bytes.Clone(record[:8])
	binary.LittleEndian.PutUint32(tooLong[4:], wire.MaxBlockPayload+1)
	for _, tc := range []struct {
		name      string
		record    []byte
		truncated bool
	}{
		{"short-network", record[:3], true},
		{"other-network", wrongNet, false},
		{"missing-length", record[:4], true},
		{"short-length", record[:6], true},
		{"empty-payload", importFrame(nil), false},
		{"missing-payload", record[:8], true},
		{"short-payload", record[:10], true},
		{"above-limit", tooLong, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bi := blockImporter{r: bytes.NewReader(tc.record)}
			data, err := bi.readBlock()
			require.Error(t, err)
			require.Nil(t, data)
			if tc.truncated {
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			}
		})
	}
	t.Run("complete-and-eof", func(t *testing.T) {
		bi := blockImporter{r: bytes.NewReader(append(record, record...))}
		for range 2 {
			data, err := bi.readBlock()
			require.NoError(t, err)
			require.Equal(t, record[8:], data)
		}
		data, err := bi.readBlock()
		require.NoError(t, err)
		require.Nil(t, data)
	})
	t.Run("exact-limit", func(t *testing.T) {
		raw := make([]byte, wire.MaxBlockPayload)
		raw[len(raw)-1] = 7
		bi := blockImporter{r: bytes.NewReader(importFrame(raw))}
		data, err := bi.readBlock()
		require.NoError(t, err)
		require.Len(t, data, wire.MaxBlockPayload)
		require.Equal(t, byte(7), data[len(data)-1])
	})
}

func TestImportBlockBoundaries(t *testing.T) {
	for _, event := range []string{"new", "duplicate", "known-genesis", "truncated", "trailing", "trailing-known", "missing-parent", "checkpoint", "wrong-checkpoint", "side-chain", "timestamp"} {
		t.Run(event, func(t *testing.T) {
			addBlockTestConfig(t)
			raw := importBytes(t, block1Hex)
			first := decodeBlockHex(t, block1Hex)
			if event == "checkpoint" || event == "wrong-checkpoint" {
				params := *activeNetParams
				hash := *first.Hash()
				if event == "wrong-checkpoint" {
					hash[0] ^= 1
				}
				params.Checkpoints = []chaincfg.Checkpoint{{Height: 1, Hash: &hash}}
				activeNetParams = &params
			}
			bi, err := newBlockImporter(importDB(t), bytes.NewReader(nil))
			require.NoError(t, err)
			if event == "checkpoint" || event == "wrong-checkpoint" {
				require.Equal(t, activeNetParams.Checkpoints, bi.chain.Checkpoints())
			}
			expectHeight := int32(0)
			wantImport, wantErr := false, false
			var absent *chainhash.Hash
			switch event {
			case "new", "checkpoint":
				wantImport, expectHeight = true, 1
			case "known-genesis":
				raw, err = btcutil.NewBlock(activeNetParams.GenesisBlock).Bytes()
				require.NoError(t, err)
			case "truncated":
				raw = raw[:len(raw)-1]
				wantErr = true
			case "trailing":
				raw = append(bytes.Clone(raw), 0)
				wantErr = true
			case "missing-parent":
				raw = importBytes(t, block2Hex)
				wantErr = true
			case "wrong-checkpoint":
				wantErr = true
			case "duplicate", "trailing-known", "side-chain", "timestamp":
				added, err := bi.processBlock(raw)
				require.NoError(t, err)
				require.True(t, added)
				expectHeight = 1
				if event == "trailing-known" {
					raw = append(bytes.Clone(raw), 0)
					wantErr = true
				}
				if event == "side-chain" || event == "timestamp" {
					msg := *first.MsgBlock()
					if event == "timestamp" {
						msg = *decodeBlockHex(t, block2Hex).MsgBlock()
						msg.Header.Timestamp = first.MsgBlock().Header.Timestamp
					}
					// Select another valid regtest nonce so the branch or
					// timestamp check is exercised independently of work.
					for range 1000 {
						msg.Header.Nonce++
						candidate := btcutil.NewBlock(&msg)
						if blockchain.CheckProofOfWork(candidate, activeNetParams.PowLimit) == nil {
							absent = candidate.Hash()
							raw, err = candidate.Bytes()
							require.NoError(t, err)
							break
						}
					}
					require.NotNil(t, absent)
					wantErr = true
				}
			}
			imported, err := bi.processBlock(raw)
			if wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if event == "timestamp" || event == "wrong-checkpoint" {
				var rule blockchain.RuleError
				require.ErrorAs(t, err, &rule)
				want := blockchain.ErrTimeTooOld
				if event == "wrong-checkpoint" {
					want = blockchain.ErrBadCheckpoint
				}
				require.Equal(t, want, rule.ErrorCode)
			}
			require.Equal(t, wantImport, imported)
			require.Equal(t, expectHeight, bi.chain.BestSnapshot().Height)
			if absent != nil {
				have, err := bi.chain.HaveBlock(absent)
				require.NoError(t, err)
				require.False(t, have)
			}
		})
	}
}

type interruptedImportIndex struct{ blockchain.IndexManager }

func (interruptedImportIndex) Init(*blockchain.BlockChain, <-chan struct{}) error {
	return nil
}

func (interruptedImportIndex) ConnectBlock(database.Tx, *btcutil.Block, []blockchain.SpentTxOut) error {
	return io.ErrShortWrite
}

func TestImportResumesStoredBlock(t *testing.T) {
	addBlockTestConfig(t)
	db := importDB(t)
	chain, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: activeNetParams, TimeSource: blockchain.NewMedianTime(),
		IndexManager: interruptedImportIndex{}, UtxoCacheMaxSize: 1 << 20,
	})
	require.NoError(t, err)
	block := decodeBlockHex(t, block1Hex)
	_, _, err = chain.ProcessBlock(block, blockchain.BFNone)
	require.ErrorIs(t, err, io.ErrShortWrite)
	require.Zero(t, chain.BestSnapshot().Height)
	have, err := chain.HaveBlock(block.Hash())
	require.NoError(t, err)
	require.True(t, have)
	records := append(importFrame(importBytes(t, block1Hex)), importFrame(importBytes(t, block2Hex))...)
	for _, want := range []int64{2, 0} {
		bi, err := newBlockImporter(db, bytes.NewReader(records))
		require.NoError(t, err)
		result := waitForImport(t, bi.Import())
		require.NoError(t, result.err)
		require.EqualValues(t, want, result.blocksImported)
		require.EqualValues(t, 2, result.blocksProcessed)
		require.Equal(t, *decodeBlockHex(t, block2Hex).Hash(), bi.chain.BestSnapshot().Hash)
	}
}

func TestImportDetachedRecord(t *testing.T) {
	addBlockTestConfig(t)
	cfg.TxIndex, cfg.AddrIndex = true, true
	db := importDB(t)
	first := decodeBlockHex(t, block1Hex)
	second := decodeBlockHex(t, block2Hex)
	records := append(importFrame(importBytes(t, block1Hex)), importFrame(importBytes(t, block2Hex))...)
	run := func() (*blockImporter, *importResults) {
		t.Helper()
		importer, err := newBlockImporter(db, bytes.NewReader(records))
		require.NoError(t, err)
		return importer, waitForImport(t, importer.Import())
	}
	bi, result := run()
	require.NoError(t, result.err)
	require.EqualValues(t, 2, result.blocksImported)
	require.NoError(t, bi.chain.InvalidateBlock(second.Hash()))
	require.NoError(t, bi.chain.FlushUtxoCache(blockchain.FlushRequired))
	require.Equal(t, *first.Hash(), bi.chain.BestSnapshot().Hash)

	// A repeated prefix is fine, but a stored and detached last block
	// must not make a short import look like it reached the file tip.
	bi, result = run()
	require.ErrorContains(t, result.err, second.Hash().String())
	require.Zero(t, result.blocksImported)
	require.EqualValues(t, 2, result.blocksProcessed)
	require.Equal(t, *first.Hash(), bi.chain.BestSnapshot().Hash)
	snapshot, err := blockchain.BestSnapshotFromDB(db)
	require.NoError(t, err)
	require.Equal(t, first.Hash(), snapshot.UTXOStateHash)
	require.NoError(t, bi.chain.ReconsiderBlock(second.Hash()))
	require.NoError(t, bi.chain.FlushUtxoCache(blockchain.FlushRequired))
	bi, result = run()
	require.NoError(t, result.err)
	require.Zero(t, result.blocksImported)
	require.EqualValues(t, 2, result.blocksProcessed)
	require.Equal(t, *second.Hash(), bi.chain.BestSnapshot().Hash)
}
