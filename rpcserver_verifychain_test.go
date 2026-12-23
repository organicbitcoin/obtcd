// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

type verifyReadDB struct {
	database.DB
	read     []chainhash.Hash
	fail     *chainhash.Hash
	redirect map[chainhash.Hash]chainhash.Hash
	record   []byte
	onRead   func()
}

type verifyReadTx struct {
	database.Tx
	db *verifyReadDB
}

func (db *verifyReadDB) View(fn func(database.Tx) error) error {
	return db.DB.View(func(tx database.Tx) error { return fn(verifyReadTx{tx, db}) })
}

func (tx verifyReadTx) FetchBlock(hash *chainhash.Hash) ([]byte, error) {
	tx.db.read = append(tx.db.read, *hash)
	if tx.db.onRead != nil {
		tx.db.onRead()
	}
	if tx.db.fail != nil && *hash == *tx.db.fail {
		return nil, errors.New("test block read error")
	}
	if wrong, ok := tx.db.redirect[*hash]; ok {
		return tx.Tx.FetchBlock(&wrong)
	}
	if tx.db.record != nil {
		return tx.db.record, nil
	}
	return tx.Tx.FetchBlock(hash)
}

func TestVerifyChainDepth(t *testing.T) {
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "verify"), chaincfg.ObtcRegTestParams.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	tracked := &verifyReadDB{DB: db}
	s := newPreviewOnDB(t, tracked, 3, 0)
	var hashes []chainhash.Hash
	for h := int32(3); h > 0; h-- {
		hash, err := s.cfg.Chain.BlockHashByHeight(h)
		require.NoError(t, err)
		hashes = append(hashes, *hash)
	}
	zero := int32(0)
	run := func(t *testing.T, depth *int32, want bool, count int) {
		t.Helper()
		tracked.read = nil
		got, err := handleVerifyChain(s, btcjson.NewVerifyChainCmd(&zero, depth), nil)
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.Equal(t, hashes[:count], tracked.read)
	}
	t.Run("entire chain", func(t *testing.T) { run(t, &zero, true, 3) })
	t.Run("default", func(t *testing.T) { run(t, nil, true, 3) })
	t.Run("bounded", func(t *testing.T) {
		depth := int32(2)
		run(t, &depth, true, 2)
		depth = 4
		run(t, &depth, true, 3)
	})
	t.Run("unreadable earlier block", func(t *testing.T) {
		tracked.fail = &hashes[2]
		defer func() { tracked.fail = nil }()
		depth := int32(2)
		run(t, &depth, true, 2)
		run(t, &zero, false, 3)
	})
	t.Run("wrong block returned", func(t *testing.T) {
		tracked.redirect = map[chainhash.Hash]chainhash.Hash{hashes[1]: hashes[2]}
		defer func() { tracked.redirect = nil }()
		depth := int32(2)
		run(t, &depth, false, 2)
	})
	t.Run("invalid arguments", func(t *testing.T) {
		negative := int32(-1)
		for _, cmd := range []*btcjson.VerifyChainCmd{
			btcjson.NewVerifyChainCmd(&zero, &negative),
			btcjson.NewVerifyChainCmd(&negative, &zero),
		} {
			_, err := handleVerifyChain(s, cmd, nil)
			var rpcErr *btcjson.RPCError
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, btcjson.RPCErrorCode(btcjson.ErrRPCInvalidParameter), rpcErr.Code)
		}
	})
	t.Run("disconnected client", func(t *testing.T) {
		tracked.read = nil
		quit := make(chan struct{})
		close(quit)
		_, err := handleVerifyChain(s, btcjson.NewVerifyChainCmd(&zero, &zero), quit)
		require.ErrorIs(t, err, ErrClientQuit)
		require.Empty(t, tracked.read)
	})
}

func TestVerifyChainTipChange(t *testing.T) {
	zero, one := int32(0), int32(1)
	for _, step := range []string{"detach", "last read", "extension", "storage", "cancel", "shutdown", "retry limit"} {
		t.Run(step, func(t *testing.T) {
			s, db := newRescanViewRPC(t, 5)
			chain := s.cfg.Chain
			client := make(chan struct{})
			s.quit = make(chan int)
			depth := &zero
			base := db.DB
			if step == "storage" {
				db.DB = failedFilterView{base}
			}
			if step == "last read" || step == "cancel" || step == "shutdown" {
				depth = &one
			}
			first, err := chain.BlockHashByHeight(2)
			require.NoError(t, err)
			events := 0
			remaining := &verifyReadDB{DB: base}
			var change func()
			change = func() {
				events++
				switch step {
				case "detach", "storage":
					db.DB = base
					require.NoError(t, chain.InvalidateBlock(first))
				case "last read", "retry limit":
					require.NoError(t, chain.InvalidateBlock(&chain.BestSnapshot().Hash))
					if step == "retry limit" {
						db.after = change
					} else {
						db.DB = remaining
					}
				case "extension":
					extendExpiryBranch(t, s, 7)
					db.DB = remaining
				case "cancel":
					close(client)
				case "shutdown":
					close(s.quit)
				}
			}
			db.after = change
			got, err := handleVerifyChain(s, btcjson.NewVerifyChainCmd(&zero, depth), client)
			db.after = nil
			switch step {
			case "cancel", "shutdown":
				require.ErrorIs(t, err, ErrClientQuit)
				require.Nil(t, got)
			case "retry limit":
				requireQueryCode(t, err, btcjson.ErrRPCInternal.Code)
				require.Nil(t, got)
				require.Equal(t, maxRPCTipAttempts, events)
			default:
				require.NoError(t, err)
				require.Equal(t, step != "storage", got)
				require.Equal(t, 1, events)
				switch step {
				case "last read":
					require.Equal(t, []chainhash.Hash{chain.BestSnapshot().Hash}, remaining.read)
				case "extension":
					require.Len(t, remaining.read, 4)
				}
			}
		})
	}
}
