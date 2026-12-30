// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package sharedutxo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/pathutil"
)

// OpenForNode only publishes a new, empty store after both a genesis
// initialization and a cold reopen and verification of its persisted state. The
// callback may never accept peers, run miners or import user data.
// Existing stores are always opened through the strict existing path.
func OpenForNode(path string, p *chaincfg.Params, genesis func(database.DB) error) (database.DB, error) {
	if err := verifyLocation(path, p); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		if err := stageGenesis(path, p, genesis); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return openStore(path, p, false)
}

func stageGenesis(path string, p *chaincfg.Params, genesis func(database.DB) error) (err error) {
	if genesis == nil {
		return errors.New("shared genesis check required")
	}
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	work, err := os.MkdirTemp(parent, ".obtc-new-shared-*")
	if err != nil {
		return err
	}
	// Only this process's private, previously nonexistent staging directory.
	// A failed publish must never clean up the destination or another writer.
	defer func() { err = errors.Join(err, os.RemoveAll(work)) }()
	candidate := filepath.Join(work, "genesis")
	// The second pass is an existing-store open. Missing markers, chain
	// state or expiry metadata must fail, even here in the private copy.
	for _, allowCreate := range []bool{true, false} {
		if err := genesisPass(candidate, p, allowCreate, genesis); err != nil {
			return err
		}
	}
	if err := pathutil.PublishNewDir(context.Background(), candidate, path); err != nil {
		return fmt.Errorf("exclusive shared publication: %w", err)
	}
	return nil
}

func genesisPass(path string, p *chaincfg.Params, create bool, genesis func(database.DB) error) (err error) {
	db, err := openStore(path, p, create)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	return genesis(db)
}
