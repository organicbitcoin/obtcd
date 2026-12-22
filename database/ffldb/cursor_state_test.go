// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func cursorStore(t *testing.T) *db {
	t.Helper()
	raw, err := database.Create(dbType, filepath.Join(t.TempDir(), "index"), chaincfg.ObtcRegTestParams.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	return raw.(*db)
}

func TestCursorDeleteTransactionState(t *testing.T) {
	db := cursorStore(t)
	name, key, value := []byte("coins"), []byte("row"), []byte("value")
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b, err := tx.Metadata().CreateBucket(name)
		if err != nil {
			return err
		}
		return b.Put(key, value)
	}))
	var closed database.Cursor
	require.NoError(t, db.View(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(name)
		c := b.Cursor()
		require.True(t, c.First())
		requireRegionError(t, c.Delete(), database.ErrTxNotWritable)
		require.Equal(t, key, c.Key())
		require.Equal(t, value, c.Value())
		require.True(t, c.Seek(key))
		require.Equal(t, value, b.Get(key))
		closed = c
		return nil
	}))
	requireRegionError(t, closed.Delete(), database.ErrTxClosed)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(name)
		c := b.Cursor()
		requireRegionError(t, c.Delete(), database.ErrIncompatibleValue)
		require.True(t, c.Last())
		require.NoError(t, c.Delete())
		require.Nil(t, b.Get(key))
		require.False(t, c.First())
		return nil
	}))
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.False(t, tx.Metadata().Bucket(name).Cursor().First())
		return nil
	}))
}
