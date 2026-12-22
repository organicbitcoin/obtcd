// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

// End only this transaction's LevelDB snapshot. Uncached reads then fail
// deterministically while the database remains available for a retry.
func stopSnapshot(tx database.Tx) {
	tx.(*transaction).snapshot.dbSnapshot.Release()
}

func TestSnapshotReadFailure(t *testing.T) {
	db := cursorStore(t)
	key, missing := []byte("stage"), []byte("missing")
	callbackErr := errors.New("callback interrupted")
	for _, mode := range []string{"view", "update", "commit", "rollback", "view callback", "update callback"} {
		t.Run(mode, func(t *testing.T) {
			read := func(tx database.Tx) error {
				b := tx.Metadata()
				require.Nil(t, b.Get(missing))
				if b.Writable() {
					require.NoError(t, b.Put(key, []byte("uncommitted")))
				}
				stopSnapshot(tx)
				require.Nil(t, b.Get(missing))
				if mode == "view callback" || mode == "update callback" {
					return callbackErr
				}
				return nil
			}
			var err error
			switch mode {
			case "view", "view callback":
				err = db.View(read)
			case "update", "update callback":
				err = db.Update(read)
			default:
				tx, startErr := db.Begin(mode == "commit")
				require.NoError(t, startErr)
				require.NoError(t, read(tx))
				if mode == "commit" {
					err = tx.Commit()
				} else {
					err = tx.Rollback()
				}
			}
			require.ErrorIs(t, err, leveldb.ErrSnapshotReleased)
			if mode == "view callback" || mode == "update callback" {
				require.ErrorIs(t, err, callbackErr)
			}
			require.NoError(t, db.View(func(tx database.Tx) error {
				require.Nil(t, tx.Metadata().Get(key))
				require.Nil(t, tx.Metadata().Get(missing))
				return nil
			}))
		})
	}
}
