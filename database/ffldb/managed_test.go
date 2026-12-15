// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"path/filepath"
	"runtime"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// Goexit executes defer statements but cannot be caught by recover. A
// leaked reader prevents Close, and a leaked writer also blocks all updates.
func TestManagedTransactionExit(t *testing.T) {
	for _, mode := range []string{"view", "update"} {
		for _, exit := range []string{"goexit", "panic"} {
			t.Run(mode+"/"+exit, func(t *testing.T) {
				db, err := database.Create(dbType, filepath.Join(t.TempDir(), "managed"), chaincfg.ObtcRegTestParams.Net)
				require.NoError(t, err)
				defer func() { require.NoError(t, db.Close()) }()
				run := db.View
				if mode == "update" {
					run = db.Update
				}
				key := []byte("aborted")
				var tx *transaction
				var callbackErr error
				var recovered interface{}
				done := make(chan struct{})
				go func() {
					defer close(done)
					defer func() { recovered = recover() }()
					callbackErr = run(func(raw database.Tx) error {
						tx = raw.(*transaction)
						if mode == "update" {
							if err := raw.Metadata().Put(key, []byte("uncommitted")); err != nil {
								return err
							}
						}
						if exit == "panic" {
							panic("interrupted callback")
						}
						runtime.Goexit()
						return nil
					})
				}()
				<-done
				require.NotNil(t, tx)
				if !tx.closed {
					// Drain the leaked transaction so the failure itself
					// does not block the rest of the test suite.
					tx.managed = false
					require.NoError(t, tx.Rollback())
					t.Fatal("managed transaction still holds its locks after callback exit")
				}
				require.NoError(t, callbackErr)
				if exit == "panic" {
					require.Equal(t, "interrupted callback", recovered)
				} else {
					require.Nil(t, recovered)
				}
				var found bool
				require.NoError(t, db.Update(func(raw database.Tx) error {
					found = raw.Metadata().Get(key) != nil
					return raw.Metadata().Put(key, []byte("committed"))
				}))
				require.False(t, found)
			})
		}
	}
}
