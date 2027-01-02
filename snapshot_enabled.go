// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package main

import (
	"context"
	"errors"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/pathutil"
	"github.com/btcsuite/btcd/internal/testsnapshot"
)

// SnapshotOptions only exists with fields in an experimental test build.
type SnapshotOptions struct {
	SnapshotSource string `long:"snapshotsource" description:"Experimental OBTC test snapshot HTTPS URL or absolute local file"`
	SnapshotPin    string `long:"snapshotpin" description:"Trusted snapshot bytes:archive-sha256:independent-state-sha256"`
}

func (c *config) snapshotSelected() bool { return c.SnapshotSource != "" || c.SnapshotPin != "" }

func (c *config) snapshotSettings(net *params) (testsnapshot.Pin, error) {
	var zero testsnapshot.Pin
	if net != &obtcTestNetParams && net != &obtcRegTestParams {
		return zero, errors.New("snapshots are restricted to OBTC testnet and regtest")
	}
	if c.DbType != "ffldb" || c.Prune < pruneMinSize || !c.NoCFilters || !c.ExpiryIndex || c.TxIndex || c.AddrIndex ||
		c.DropAddrIndex || c.DropCfIndex || c.DropTxIndex || c.ReindexExpiry || c.Generate || c.RegressionTest {
		return zero, errors.New("use pruned ffldb, --nocfilters and --expiryindex without maintenance, historical indexes or automatic mining")
	}
	normalDir, err := pathutil.Resolve(defaultDataDir)
	if err != nil {
		return zero, err
	}
	selected, err := pathutil.Resolve(c.DataDir)
	if err != nil {
		return zero, err
	}
	if pathutil.Overlap(normalDir, selected) {
		return zero, errors.New("choose a separate test snapshot --datadir")
	}
	if c.SnapshotSource == "" {
		return zero, errors.New("missing --snapshotsource")
	}
	return testsnapshot.ParsePin(c.SnapshotPin)
}

func (c *config) checkSnapshot(net *params) error {
	if !c.snapshotSelected() {
		return nil
	}
	_, err := c.snapshotSettings(net)
	return err
}

func (c *config) openNodeDB(interrupt <-chan struct{}) (database.DB, error) {
	if !c.snapshotSelected() {
		return loadBlockDB()
	}
	pin, err := c.snapshotSettings(activeNetParams)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-interrupt:
			cancel()
		case <-ctx.Done():
		}
	}()
	btcdLog.Infof("Opening operator-pinned OBTC test snapshot before P2P and RPC startup")
	db, info, err := testsnapshot.Open(ctx, c.blockDbPath(c.DbType, activeNetParams), activeNetParams.Params, c.SnapshotSource, pin)
	if err != nil {
		return nil, err
	}
	btcdLog.Infof("Test snapshot origin %d through %d, state %s", info.Base, info.Height, info.State)
	return db, nil
}

func (c *config) snapshotManager(s *server, manager blockchain.IndexManager) blockchain.IndexManager {
	if c.snapshotSelected() {
		return testsnapshot.WithMirror(s.db, s.chainParams, manager, s.expiryIndex)
	}
	return manager
}
