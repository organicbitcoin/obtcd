// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"errors"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/database"
)

// pinnedSource checks the durable UTXO checkpoint inside the same read
// transaction as each scan, including the second pass over the source.
type pinnedSource struct {
	database.DB
	tip Tip
}

// View rejects stale or partially migrated state before delivering any rows.
func (db pinnedSource) View(fn func(database.Tx) error) error {
	return db.DB.View(func(tx database.Tx) error {
		if err := blockchain.VerifyUTXOCheckpoint(tx, db.tip.Height, db.tip.Hash); err != nil {
			return err
		}
		return fn(tx)
	})
}

// BuildLocatorFromUTXODB reads an offline copy of a cleanly stopped node
// without writing a separate row export. The caller owns the database and
// must provide independent pins, including an amount-sensitive digest. The
// tip block must still be readable. No old creation blocks are required.
// Always put the new file and its temporary data outside the node directory.
func BuildLocatorFromUTXODB(ctx context.Context, path string, cfg Config, db database.DB) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	if db == nil || cfg.Params == nil || cfg.Params.GenesisHash == nil || cfg.ExpectedRoot == nil || cfg.ExpectedPointDigest == nil {
		return Info{}, errors.New("missing compact UTXO database, network or verification pins")
	}
	input := pinnedSource{DB: db, tip: cfg.Tip}
	genesis, err := blockchain.HashByHeightFromDB(input, 0)
	if err != nil {
		return Info{}, err
	}
	if *genesis != *cfg.Params.GenesisHash {
		return Info{}, errors.New("compact UTXO database genesis mismatch")
	}
	return BuildLocatorFromUTXO(ctx, path, cfg, func(visit func(expiryindex.ShadowUTXO) error) error {
		return blockchain.ForEachUTXOInDB(input, func(u blockchain.UTXOSnapshotEntry) error {
			return visit(expiryindex.ShadowUTXO{OutPoint: u.OutPoint, CreateHeight: u.BlockHeight, Amount: u.Amount, IsCoinBase: u.IsCoinBase})
		})
	})
}
