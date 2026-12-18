// Copyright (c) 2013-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"

	"github.com/btcsuite/btcd/database"
)

func (cmd *importCmd) importFile(target dbTarget) (importStats, error) {
	file, err := os.Open(cmd.InFile)
	if err != nil {
		return importStats{}, err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	input, err := prepareImportInput(ctx, file)
	if err != nil {
		return importStats{}, errors.Join(err, file.Close())
	}
	return cmd.importStream(ctx, input, target)
}

// Closing the input on interrupt also wakes a blocked pipe read. The
// import loop owns the database and finishes its current update before
// closing it. Wait for the input close on both paths.
func (cmd *importCmd) importStream(ctx context.Context, file io.ReadCloser, target dbTarget) (importStats, error) {
	closed := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() { closed <- file.Close() })
	stats, err := cmd.importBlocks(ctx, file, target.net, func() (database.DB, error) {
		cmd.cfg.log.Infof("Loading block database from '%s'", target.path)
		return target.open(true)
	})
	if stop() {
		return stats, errors.Join(err, ctx.Err(), file.Close())
	}
	return stats, errors.Join(ctx.Err(), err, <-closed)
}
