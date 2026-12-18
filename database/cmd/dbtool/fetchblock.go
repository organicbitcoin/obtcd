// Copyright (c) 2015-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
)

type fetchBlockCmd struct{ cfg *config }

func parseBlockHash(text string) (*chainhash.Hash, error) {
	h, err := chainhash.NewHashFromStr(text)
	if err != nil || text == "" {
		return nil, usageError("expected a non-empty hexadecimal block hash of at most 64 digits")
	}
	return h, nil
}

func (cmd *fetchBlockCmd) Execute(args []string) error {
	if len(args) != 1 {
		return usageError("fetchblock requires " + cmd.Usage())
	}
	hash, err := parseBlockHash(args[0])
	if err != nil {
		return err
	}
	return cmd.cfg.view(func(tx database.Tx) error {
		cmd.cfg.log.Infof("Fetching block %s", hash)
		start := time.Now()
		raw, err := tx.FetchBlock(hash)
		if err != nil {
			return err
		}
		cmd.cfg.log.Infof("Loaded block in %v", time.Since(start))
		_, err = fmt.Fprintf(cmd.cfg.out, "Block Hex: %x\n", raw)
		return err
	})
}

func (*fetchBlockCmd) Usage() string { return "<block-hash>" }
