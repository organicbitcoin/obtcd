// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package main

import (
	"errors"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/pathutil"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/internal/testsnapshot"
)

// SharedOptions is present only in the experimental test build.
type SharedOptions struct {
	SharedUTXO bool `long:"sharedutxo" description:"Experimental test-only shared UTXO and expiry store, use a fresh data directory"`
}

func (c *config) checkShared(network *params) error {
	if !c.SharedUTXO {
		return nil
	}
	if network != &obtcTestNetParams && network != &obtcRegTestParams {
		return errors.New("--sharedutxo requires OBTC testnet or regtest")
	}
	if c.snapshotSelected() || c.DbType != "ffldb" || c.Prune < pruneMinSize || !c.NoCFilters || !c.ExpiryIndex ||
		c.TxIndex || c.AddrIndex || c.DropAddrIndex || c.DropTxIndex || c.DropCfIndex || c.ReindexExpiry ||
		c.Generate || c.RegressionTest || c.DisableCheckpoints {
		return errors.New("--sharedutxo requires pruned ffldb, --nocfilters, --expiryindex and checkpoints without snapshots, maintenance, historical indexes or automatic mining")
	}
	normal, err := pathutil.Resolve(defaultDataDir)
	if err != nil {
		return err
	}
	path, err := pathutil.Resolve(c.DataDir)
	if err != nil {
		return err
	}
	if pathutil.Overlap(normal, path) {
		return errors.New("choose a separate --datadir for the shared test store")
	}
	return nil
}

func (c *config) openConfiguredDB(interrupt <-chan struct{}) (database.DB, error) {
	if !c.SharedUTXO {
		return c.openNodeDB(interrupt)
	}
	if err := c.checkShared(activeNetParams); err != nil {
		return nil, err
	}
	btcdLog.Warnf("Experimental test-only shared UTXO/expiry storage, full audit on restart")
	path := c.blockDbPath(c.DbType, activeNetParams)
	if err := testsnapshot.CheckPath(path); err != nil {
		return nil, err
	}
	db, err := sharedutxo.Open(path, activeNetParams.Params)
	if err != nil {
		return nil, err
	}
	if err := db.View(testsnapshot.CheckUnmanaged); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return db, nil
}

func (c *config) sharedManager(s *server, manager blockchain.IndexManager) blockchain.IndexManager {
	if c.SharedUTXO {
		return &expiryindex.SharedManager{ExpiryIndex: s.expiryIndex}
	}
	return manager
}
