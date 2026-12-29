// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package compact

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func testMirrorRoot(rows ...Row) [32]byte {
	mh := expiryindex.NewMuHash()
	for _, row := range rows {
		b := canonical(row)
		mh.Add(b[:44])
	}
	return mh.Digest()
}

func TestSnapshotMirrorTransaction(t *testing.T) {
	ctx := context.Background()
	net := &chaincfg.ObtcTestNetParams
	db, path := testDestination(t)
	old := Tip{Height: 410, Hash: chainhash.Hash{1}}
	next := Tip{Height: 411, Hash: chainhash.Hash{2}}
	row := Row{OutPoint: wire.OutPoint{Hash: chainhash.Hash{1}, Index: 623}, ExpiryKey: 151, Amount: 123}
	stable := Row{OutPoint: wire.OutPoint{Hash: chainhash.Hash{1}, Index: 624}, ExpiryKey: 151, Amount: 456}
	fresh := Row{OutPoint: wire.OutPoint{Hash: chainhash.Hash{7}, Index: 1}, ExpiryKey: 555, Amount: 999}
	ephemeral := fresh
	ephemeral.OutPoint.Index = 2
	oldRoot, nextRoot := testMirrorRoot(row, stable), testMirrorRoot(fresh, stable)
	edits := []Edit{{Row: row, Remove: true}, {Row: fresh}, {Row: ephemeral}, {Row: ephemeral, Remove: true}}
	require.Error(t, db.Update(func(tx database.Tx) error {
		return InitTestMirror(ctx, tx, &chaincfg.ObtcMainNetParams, old, []Row{row, stable}, oldRoot)
	}))
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return InitTestMirror(ctx, tx, net, old, []Row{row, stable}, oldRoot)
	}))
	check := func(tip Tip, root [32]byte, one Row) Revision {
		t.Helper()
		var rev Revision
		seen := make(map[Row]int)
		require.NoError(t, db.View(func(tx database.Tx) error {
			var err error
			rev, err = AuditTestMirror(ctx, tx, net, tip, root, 2, func(row Row) error { seen[row]++; return nil })
			return err
		}))
		require.Equal(t, map[Row]int{stable: 2, one: 2}, seen)
		return rev
	}
	before := check(old, oldRoot, row)
	changed := row
	changed.Amount++
	require.Equal(t, oldRoot, testMirrorRoot(changed, stable))
	require.Error(t, db.Update(func(tx database.Tx) error {
		return UpdateTestMirror(tx, net, old, next, []Edit{{Row: changed, Remove: true}, {Row: fresh}}, nextRoot)
	}))
	require.Equal(t, before, check(old, oldRoot, row))
	abort := errors.New("fail outer transaction after all pages were written")
	err := db.Update(func(tx database.Tx) error {
		if err := tx.Metadata().Put([]byte("other-write"), []byte{1}); err != nil {
			return err
		}
		if err := UpdateTestMirror(tx, net, old, next, edits, nextRoot); err != nil {
			return err
		}
		return abort
	})
	require.ErrorIs(t, err, abort)
	require.NoError(t, db.Close())
	db, err = database.Open("ffldb", path, net.Net)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	require.Equal(t, before, check(old, oldRoot, row))
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.Nil(t, tx.Metadata().Get([]byte("other-write")))
		return nil
	}))
	attach := func(tx database.Tx) error { return UpdateTestMirror(tx, net, old, next, edits, nextRoot) }
	require.NoError(t, db.Update(attach))
	after := check(next, nextRoot, fresh)
	require.Error(t, db.Update(attach))
	require.Equal(t, after, check(next, nextRoot, fresh))
	undo := []Edit{{Row: ephemeral}, {Row: ephemeral, Remove: true}, {Row: fresh, Remove: true}, {Row: row}}
	require.NoError(t, db.Update(func(tx database.Tx) error { return UpdateTestMirror(tx, net, next, old, undo, oldRoot) }))
	check(old, oldRoot, row)
	// An untouched page is part of the publication, too.
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(mirrorBucket).Bucket(tableNames[byExpiry])
		key := dbKey(stable.ExpiryKey)
		raw := bytes.Clone(b.Get(key))
		raw[len(raw)-1] ^= 1
		return b.Put(key, raw)
	}))
	require.ErrorContains(t, db.Update(func(tx database.Tx) error {
		return UpdateTestMirror(tx, net, old, next, []Edit{{Row: fresh}}, testMirrorRoot(fresh, stable, row))
	}), "checksum mismatch")
}
