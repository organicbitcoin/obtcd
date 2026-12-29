// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build !obtcsnapshot || (!darwin && !linux)

package main

import (
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/database"
)

// SnapshotOptions is empty in ordinary builds. No extra flags, storage
// formats or transport are linked into the standard node.
type SnapshotOptions struct{}

func (*config) snapshotSelected() bool { return false }

func (c *config) checkSnapshot(_ *params) error { return nil }

func (c *config) openNodeDB(_ <-chan struct{}) (database.DB, error) { return loadBlockDB() }

func (c *config) snapshotManager(s *server, manager blockchain.IndexManager) blockchain.IndexManager {
	return manager
}
