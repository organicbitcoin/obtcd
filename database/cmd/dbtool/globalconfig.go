// Copyright (c) 2015-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btclog"
)

// config belongs to one command invocation. Resolve the network directory
// without changing the user-supplied data root.
type config struct {
	DataDir        string `short:"b" long:"datadir" description:"Location of the btcd data directory"`
	DbType         string `long:"dbtype" description:"Database backend to use for the block chain"`
	RegressionTest bool   `long:"regtest" description:"Use the regression test network"`
	SimNet         bool   `long:"simnet" description:"Use the simulation test network"`
	TestNet3       bool   `long:"testnet" description:"Use the test network (version 3)"`
	TestNet4       bool   `long:"testnet4" description:"Use the test network (version 4)"`

	out io.Writer
	log btclog.Logger
}

type dbTarget struct {
	path   string
	dbType string
	net    wire.BitcoinNet
}

func (cfg *config) target() (dbTarget, error) {
	selected := &chaincfg.MainNetParams
	count := 0
	for _, choice := range []struct {
		enabled bool
		params  *chaincfg.Params
	}{
		{cfg.RegressionTest, &chaincfg.RegressionNetParams},
		{cfg.SimNet, &chaincfg.SimNetParams},
		{cfg.TestNet3, &chaincfg.TestNet3Params},
		{cfg.TestNet4, &chaincfg.TestNet4Params},
	} {
		if choice.enabled {
			count++
			selected = choice.params
		}
	}
	if count > 1 {
		return dbTarget{}, usageError("select only one of --testnet, --testnet4, --regtest and --simnet")
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return dbTarget{}, usageError("a data directory is required")
	}
	if !slices.Contains(database.SupportedDrivers(), cfg.DbType) {
		return dbTarget{}, usageError(fmt.Sprintf("unknown database type %q, supported types %v", cfg.DbType, database.SupportedDrivers()))
	}
	dir := selected.Name
	if selected.Net == wire.TestNet3 {
		// The legacy testnet3 data directory is named testnet.
		dir = "testnet"
	}
	return dbTarget{path: filepath.Join(cfg.DataDir, dir, "blocks_"+cfg.DbType), dbType: cfg.DbType, net: selected.Net}, nil
}

// Only the test importer can create a database, and only after reading
// the first complete record. A failed query must not initialize a new DB.
func (target dbTarget) open(create bool) (database.DB, error) {
	db, err := database.Open(target.dbType, target.path, target.net)
	var dbErr database.Error
	if !create || !errors.As(err, &dbErr) || dbErr.ErrorCode != database.ErrDbDoesNotExist {
		return db, err
	}
	if err := os.MkdirAll(filepath.Dir(target.path), 0700); err != nil {
		return nil, err
	}
	return database.Create(target.dbType, target.path, target.net)
}

func (cfg *config) view(fn func(database.Tx) error) (err error) {
	target, err := cfg.target()
	if err != nil {
		return err
	}
	cfg.log.Infof("Loading block database from '%s'", target.path)
	db, err := target.open(false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	return db.View(fn)
}
