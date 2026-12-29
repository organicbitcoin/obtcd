// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package sharedutxo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Also runs in default builds. Neither a missing outer marker nor an
// incomplete bootstrap makes the native empty UTXO table authoritative.
func TestSharedMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store")
	require.NoError(t, CheckPath(path))
	db, err := database.Create("ffldb", path, wire.ObtcRegNet)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.View(CheckAccess))
	marker := filepath.Join(path, markerName)
	require.NoError(t, os.WriteFile(marker, nil, 0600))
	require.ErrorIs(t, CheckPath(path), errManaged)
	require.NoError(t, os.Remove(marker))
	for _, name := range [][]byte{[]byte(markerName), coinsName, routesName, guardName} {
		err := db.Update(func(tx database.Tx) error {
			if string(name) == markerName {
				if err := tx.Metadata().Put(name, []byte{1}); err != nil {
					return err
				}
			} else if _, err := tx.Metadata().CreateBucket(name); err != nil {
				return err
			}
			return CheckAccess(tx)
		})
		require.ErrorIs(t, err, errManaged)
		require.NoError(t, db.View(CheckAccess))
	}
}
