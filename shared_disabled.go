// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build !obtcshared || (!darwin && !linux)

package main

import (
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/database"
)

type SharedOptions struct{}

func (c *config) checkShared(_ *params) error { return nil }

func (c *config) openConfiguredDB(interrupt <-chan struct{}) (database.DB, error) {
	return c.openNodeDB(interrupt)
}

func (c *config) sharedManager(_ *server, manager blockchain.IndexManager) blockchain.IndexManager {
	return manager
}
