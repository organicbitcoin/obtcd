// Copyright (c) 2015-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

type headersCmd struct {
	cfg  *config
	Bulk bool `long:"bulk" description:"Load headers in bounded batches"`
}

const headerBatchSize = 4096

func checkHeader(hash chainhash.Hash, raw []byte) error {
	if len(raw) != wire.MaxBlockHeaderPayload || chainhash.DoubleHashH(raw) != hash {
		return fmt.Errorf("stored header does not match block %s", hash)
	}
	return nil
}

// loadHeaders walks the ffldb index once. FetchBlockHeaders returns its
// results in request order, so each header can be checked against its key.
func loadHeaders(tx database.Tx, bulk bool) (int, error) {
	bucket := tx.Metadata().Bucket([]byte("ffldb-blockidx"))
	if bucket == nil {
		return 0, errors.New("ffldb block index not found")
	}
	var hashes []chainhash.Hash
	if bulk {
		hashes = make([]chainhash.Hash, 0, headerBatchSize)
	}
	loaded := 0
	flush := func() error {
		if len(hashes) == 0 {
			return nil
		}
		headers, err := tx.FetchBlockHeaders(hashes)
		if err != nil {
			return err
		}
		if len(headers) != len(hashes) {
			return fmt.Errorf("got %d headers, expected %d", len(headers), len(hashes))
		}
		for i, raw := range headers {
			if err := checkHeader(hashes[i], raw); err != nil {
				return err
			}
		}
		loaded += len(headers)
		hashes = hashes[:0]
		return nil
	}
	err := bucket.ForEach(func(key, _ []byte) error {
		hash, err := chainhash.NewHash(key)
		if err != nil {
			return fmt.Errorf("invalid block index key: %w", err)
		}
		if bulk {
			hashes = append(hashes, *hash)
			if len(hashes) == headerBatchSize {
				return flush()
			}
			return nil
		}
		raw, err := tx.FetchBlockHeader(hash)
		if err != nil {
			return err
		}
		if err := checkHeader(*hash, raw); err != nil {
			return err
		}
		loaded++
		return nil
	})
	if err != nil {
		return 0, err
	}
	if err := flush(); err != nil {
		return 0, err
	}
	return loaded, nil
}

func (cmd *headersCmd) Execute(args []string) error {
	if len(args) != 0 {
		return usageError("loadheaders takes no positional arguments")
	}
	var count int
	var elapsed time.Duration
	err := cmd.cfg.view(func(tx database.Tx) error {
		start := time.Now()
		var err error
		count, err = loadHeaders(tx, cmd.Bulk)
		elapsed = time.Since(start)
		return err
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.cfg.out, "Loaded %d headers in %v (including index traversal and verification)\n", count, elapsed)
	return err
}
