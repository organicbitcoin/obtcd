// Copyright (c) 2015-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
)

type blockRegionCmd struct{ cfg *config }

func (cmd *blockRegionCmd) Execute(args []string) error {
	if len(args) != 3 {
		return usageError("fetchblockregion requires " + cmd.Usage())
	}
	hash, err := parseBlockHash(args[0])
	if err != nil {
		return err
	}
	offset, err := strconv.ParseUint(args[1], 10, 32)
	if err != nil {
		return usageError("expected a uint32 start offset")
	}
	size, err := strconv.ParseUint(args[2], 10, 32)
	if err != nil || size == 0 || offset+size > math.MaxUint32 {
		return usageError("expected a positive length with an end offset in uint32 range")
	}
	return cmd.cfg.view(func(tx database.Tx) error {
		cmd.cfg.log.Infof("Fetching block region %s<%d:%d>", hash, offset, offset+size-1)
		region := database.BlockRegion{Hash: hash, Offset: uint32(offset), Len: uint32(size)}
		start := time.Now()
		raw, err := tx.FetchBlockRegion(&region)
		if err != nil {
			return err
		}
		cmd.cfg.log.Infof("Loaded block region in %v", time.Since(start))
		_, err = fmt.Fprintf(cmd.cfg.out, "Double Hash: %s\nRegion Hex: %x\n", chainhash.DoubleHashH(raw), raw)
		return err
	})
}

func (*blockRegionCmd) Usage() string { return "<block-hash> <start-offset> <length-of-region>" }
