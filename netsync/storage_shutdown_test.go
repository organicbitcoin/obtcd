// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestStorageCapacityErrors(t *testing.T) {
	causes := []error{syscall.ENOSPC, syscall.EDQUOT}
	if runtime.GOOS == "windows" {
		causes = append(causes, syscall.Errno(39), syscall.Errno(112), syscall.Errno(1295))
	}
	for _, cause := range causes {
		fileErr := &os.PathError{Op: "write", Path: "blocks", Err: cause}
		wrapped := database.Error{ErrorCode: database.ErrDriverSpecific,
			Err: errors.Join(errors.New("rollback"), fileErr)}
		require.True(t, database.IsStorageUnavailable(wrapped), "underlying error %v", cause)
	}
	corruption := database.Error{ErrorCode: database.ErrCorruption}
	require.True(t, database.IsStorageUnavailable(&corruption))
	require.True(t, database.IsStorageUnavailable(fmt.Errorf("load: %w", corruption)))
	rollback := database.Error{ErrorCode: database.ErrDriverSpecific}
	require.True(t, database.IsStorageUnavailable(errors.Join(rollback, corruption)))
	rollback.Err = fmt.Errorf("commit: %w", corruption)
	require.True(t, database.IsStorageUnavailable(rollback))
	require.False(t, database.IsStorageUnavailable(database.Error{ErrorCode: database.ErrBlockNotFound}))
	require.False(t, database.IsStorageUnavailable(errors.New("temporary read error")))
	require.False(t, database.IsStorageUnavailable(nil))
}

type syncWriteFailure struct {
	database.DB
	err error
}

func (db *syncWriteFailure) Update(f func(database.Tx) error) error {
	if db.err != nil {
		err := db.err
		db.err = nil
		return err
	}
	return db.DB.Update(f)
}

func TestStorageFailureStopsSync(t *testing.T) {
	for _, mode := range []string{"disk full", "corrupt index", "peer", "temporary"} {
		t.Run(mode, func(t *testing.T) {
			params := &chaincfg.ObtcRegTestParams
			block := syncBlocks(t, params, 1)[0]
			raw, err := database.Create("ffldb", filepath.Join(t.TempDir(), "blocks"), params.Net)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, raw.Close()) })
			db := &syncWriteFailure{DB: raw}
			chain := testChainWithDB(t, db, params, chaincfg.Checkpoint{Height: 1, Hash: block.Hash()})
			sm, err := New(&Config{Chain: chain, MaxPeers: 2})
			require.NoError(t, err)
			t.Cleanup(func() { _ = sm.Stop() })
			_, notifier := newReorgPool(sm, func() int32 { return chain.BestSnapshot().Height })
			sm.peerNotifier = &headerNotifier{notifier}
			var cause error = syscall.ENOSPC
			switch mode {
			case "corrupt index":
				cause = database.Error{ErrorCode: database.ErrCorruption, Description: "unreadable index"}
			case "temporary":
				cause = errors.New("temporary write failure")
			}
			db.err = fmt.Errorf("write block: %w", cause)
			if mode == "peer" {
				p, r := observeSyncPeer(t, params, 1, syncServices)
				sm.handleNewPeerMsg(p)
				requireHeaderRequest(t, r, params.GenesisHash, block.Hash())
				sendSyncHeaders(t, sm, p, block)
				requireBlockRequests(t, r, block)
				sm.Start()
				done := make(chan struct{}, 1)
				sm.QueueBlock(block, p, done)
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("missing peer completion")
				}
			} else {
				sm.Start()
				_, err = sm.ProcessBlock(block, 0)
				require.ErrorIs(t, err, cause)
			}
			require.Zero(t, chain.BestSnapshot().Height)
			if mode == "temporary" {
				_, err = sm.ProcessBlock(block, 0)
				require.NoError(t, err)
				require.Equal(t, *block.Hash(), chain.BestSnapshot().Hash)
				require.NoError(t, sm.Stop())
				select {
				case <-sm.StorageFailed():
					t.Fatal("temporary error requested shutdown")
				default:
				}
				return
			}
			select {
			case <-sm.StorageFailed():
			case <-time.After(5 * time.Second):
				t.Fatal("no storage failure notification")
			}
			_, err = sm.ProcessBlock(block, 0)
			require.ErrorIs(t, err, ErrShutdown)
			require.ErrorIs(t, sm.Stop(), cause)
			require.ErrorIs(t, sm.Stop(), cause)
			require.Zero(t, chain.BestSnapshot().Height)
		})
	}
}
