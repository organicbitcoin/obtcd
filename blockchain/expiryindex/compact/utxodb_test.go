// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/internal/testhelper"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// TestBuildLocatorFromUTXODB uses a normally accepted regtest block. The
// only indexed output is immature and would be lost in a mature-only export.
func TestBuildLocatorFromUTXODB(t *testing.T) {
	ctx := context.Background()
	params := &chaincfg.ObtcRegTestParams
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "source"), params.Net)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	chain, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: params, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
	})
	require.NoError(t, err)
	tx := wire.NewMsgTx(1)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: math.MaxUint32}, []byte{2, 1, 0}, nil))
	tx.AddTxOut(wire.NewTxOut(123, []byte{txscript.OP_TRUE}))
	header := wire.BlockHeader{Version: 4, PrevBlock: *params.GenesisHash, MerkleRoot: tx.TxHash(), Bits: params.PowLimitBits,
		Timestamp: params.GenesisBlock.Header.Timestamp.Add(10 * time.Minute)}
	require.True(t, testhelper.SolveBlock(&header))
	block := wire.NewMsgBlock(&header)
	require.NoError(t, block.AddTransaction(tx))
	active, orphan, err := chain.ProcessBlock(btcutil.NewBlock(block), blockchain.BFNone)
	require.NoError(t, err)
	require.True(t, active)
	require.False(t, orphan)
	require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))
	op := wire.OutPoint{Hash: tx.TxHash()}
	var data [52]byte
	copy(data[:], op.Hash[:])
	binary.BigEndian.PutUint64(data[36:], 145)
	binary.BigEndian.PutUint64(data[44:], 123)
	point := sha256.Sum256(data[:])
	cfg := Config{
		Params: params, Tip: Tip{Hash: header.BlockHash(), Height: 1},
		InputRows: 1, ExpectedPointDigest: &point,
	}
	root, err := reference(t, cfg, []expiryindex.ShadowUTXO{
		{OutPoint: op, CreateHeight: 1, IsCoinBase: true, Amount: 123},
	}).GetAccumulatorDigest()
	require.NoError(t, err)
	cfg.ExpectedRoot = &root
	path := filepath.Join(t.TempDir(), "index.loc")
	for _, change := range []func(*Config){
		func(c *Config) { c.Tip.Height-- },
		func(c *Config) { c.Tip.Hash[0]++ },
		func(c *Config) { c.Params = &chaincfg.ObtcTestNetParams },
		func(c *Config) { c.InputRows = 0 },
		func(c *Config) { c.ExpectedRoot = nil },
		func(c *Config) { c.ExpectedRoot = &[32]byte{1} },
		func(c *Config) { c.ExpectedPointDigest = nil },
		func(c *Config) { c.ExpectedPointDigest = &[32]byte{1} },
	} {
		bad := cfg
		change(&bad)
		_, err = BuildLocatorFromUTXODB(ctx, path, bad, db)
		require.Error(t, err)
		require.NoFileExists(t, path)
	}
	info, err := BuildLocatorFromUTXODB(ctx, path, cfg, db)
	require.NoError(t, err)
	require.Equal(t, root, info.Root)
	require.Equal(t, point, info.PointDigest)
	loc, err := OpenLocator(path, info.Seal)
	require.NoError(t, err)
	got, ok, err := loc.Lookup(op)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, Row{OutPoint: op, ExpiryKey: 145, Amount: 123}, got)
	require.NoError(t, loc.Close())
	require.NoError(t, db.View(func(tx database.Tx) error {
		return blockchain.VerifyUTXOCheckpoint(tx, 1, header.BlockHash())
	}))
}
