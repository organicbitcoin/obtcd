// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// An importer can parse consecutive records using the same read buffer.
// StoreBlock needs the original bytes until the enclosing batch commits.
func TestPendingBlockBufferReuse(t *testing.T) {
	params := &chaincfg.RegressionNetParams
	path := filepath.Join(t.TempDir(), "blocks")
	db, err := database.Create(dbType, path, params.Net)
	require.NoError(t, err)
	defer func() {
		if db != nil {
			require.NoError(t, db.Close())
		}
	}()
	var hashes []chainhash.Hash
	var records [][]byte
	for n := uint32(0); n < 3; n++ {
		msg := params.GenesisBlock.Copy()
		msg.Header.Nonce = n
		b := btcutil.NewBlock(msg)
		raw, err := b.Bytes()
		require.NoError(t, err)
		hashes = append(hashes, *b.Hash())
		records = append(records, raw)
	}
	check := func(tx database.Tx) error {
		blocks, err := tx.FetchBlocks(hashes)
		if err != nil {
			return err
		}
		require.Equal(t, records, blocks)
		headers, err := tx.FetchBlockHeaders(hashes)
		if err != nil {
			return err
		}
		for i, header := range headers {
			require.Equal(t, records[i][:blockHdrSize], header)
		}
		return nil
	}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		buf := bytes.Clone(records[0])
		for _, raw := range records {
			copy(buf, raw)
			b, err := btcutil.NewBlockFromBytes(buf)
			if err != nil {
				return err
			}
			if err := tx.StoreBlock(b); err != nil {
				return err
			}
		}
		return check(tx)
	}))
	require.NoError(t, db.View(check))
	require.NoError(t, db.Close())
	db, err = database.Open(dbType, path, params.Net)
	require.NoError(t, err)
	require.NoError(t, db.View(check))
}
