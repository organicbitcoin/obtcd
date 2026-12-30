// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package main

import (
	"errors"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/chaincfg"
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
	p := activeNetParams.Params
	db, err := sharedutxo.OpenForNode(path, p, func(store database.DB) error {
		return c.checkSharedGenesis(store, p, interrupt)
	})
	if err != nil {
		return nil, err
	}
	if err := db.View(testsnapshot.CheckUnmanaged); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return db, nil
}

// Build and then independently reopen the genesis chain and its index
// before exposing the new directory to the server. No listeners, miners
// or peer services are started while the database is being staged.
func (c *config) checkSharedGenesis(store database.DB, p *chaincfg.Params, interrupt <-chan struct{}) error {
	if interruptRequested(interrupt) {
		return blockchain.ErrInterruptRequested
	}
	idx, err := expiryindex.NewExpiryIndex(store, p)
	if err != nil {
		return err
	}
	manager := &expiryindex.SharedManager{ExpiryIndex: idx}
	chain, err := blockchain.New(&blockchain.Config{
		DB:               store,
		ChainParams:      p,
		TimeSource:       blockchain.NewMedianTime(),
		Interrupt:        interrupt,
		IndexManager:     manager,
		ReapPrefixSource: idx,
		Prune:            c.Prune * 1024 * 1024,
		Checkpoints:      mergeCheckpoints(p.Checkpoints, c.addCheckpoints),
		// Both staging passes only read genesis. Do not allocate a full
		// runtime cache for each before creating the actual node.
		UtxoCacheMaxSize: 8 << 20,
		IndexManagerSetup: func(chain *blockchain.BlockChain) error {
			idx.SetChainAccessor(blockchain.NewExpiryChainAccessor(chain))
			return nil
		},
	})
	if err != nil {
		return err
	}
	if best := chain.BestSnapshot(); best.Height != 0 || best.Hash != *p.GenesisHash {
		return errors.New("expected only genesis in staged shared store")
	}
	if interruptRequested(interrupt) {
		return blockchain.ErrInterruptRequested
	}
	return nil
}

func (c *config) sharedManager(s *server, manager blockchain.IndexManager) blockchain.IndexManager {
	if c.SharedUTXO {
		return &expiryindex.SharedManager{ExpiryIndex: s.expiryIndex}
	}
	return manager
}
