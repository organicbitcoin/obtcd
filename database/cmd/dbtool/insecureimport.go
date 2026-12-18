// Copyright (c) 2015-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

type importCmd struct {
	cfg      *config
	InFile   string `short:"i" long:"infile" description:"File containing the block(s)"`
	Progress int    `short:"p" long:"progress" description:"Progress interval in seconds (0 disables progress messages)"`
}

type importStats struct {
	processed int64
	imported  int64
}

// readBlock reads exactly one bootstrap record. Only EOF before the
// network field denotes a clean end of the stream.
func readBlock(r io.Reader, network wire.BitcoinNet) (*btcutil.Block, error) {
	var header [8]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		if err == io.EOF {
			return nil, nil
		}
		return nil, err
	}
	net := wire.BitcoinNet(binary.LittleEndian.Uint32(header[:4]))
	if net != network {
		return nil, fmt.Errorf("network mismatch, got %08x, want %08x", uint32(net), uint32(network))
	}
	length := binary.LittleEndian.Uint32(header[4:])
	if length == 0 || length > wire.MaxBlockPayload {
		return nil, fmt.Errorf("invalid block payload length %d", length)
	}
	raw := make([]byte, length)
	if _, err := io.ReadFull(r, raw); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	block, err := btcutil.NewBlockFromBytes(raw)
	if err != nil {
		return nil, fmt.Errorf("decode block: %w", err)
	}
	if block.MsgBlock().SerializeSize() != len(raw) {
		return nil, errors.New("unexpected trailing data after block")
	}
	return block, nil
}

// storeBlock skips duplicates and requires a known parent for non-root
// blocks. This testing utility does not validate consensus or chain state.
func storeBlock(tx database.Tx, block *btcutil.Block) (bool, error) {
	known, err := tx.HasBlock(block.Hash())
	if err != nil || known {
		return false, err
	}
	prev := block.MsgBlock().Header.PrevBlock
	if prev != (chainhash.Hash{}) {
		found, err := tx.HasBlock(&prev)
		if err != nil {
			return false, err
		}
		if !found {
			return false, fmt.Errorf("block %s has missing parent %s", block.Hash(), prev)
		}
	}
	if err := tx.StoreBlock(block); err != nil {
		return false, err
	}
	return true, nil
}

// Read and commit in archive order. Never read a subsequent record after
// a failed write or close the database while a write is in flight.
func (cmd *importCmd) importBlocks(ctx context.Context, r io.Reader, network wire.BitcoinNet,
	open func() (database.DB, error)) (stats importStats, err error) {
	var db database.DB
	defer func() {
		if db != nil {
			err = errors.Join(err, db.Close())
		}
	}()
	interval := time.Duration(cmd.Progress) * time.Second
	last := time.Now()
	for {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		block, err := readBlock(r, network)
		if err != nil {
			return stats, fmt.Errorf("read record %d: %w", stats.processed+1, err)
		}
		if block == nil {
			return stats, nil
		}
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if db == nil {
			db, err = open()
			if err != nil {
				return stats, err
			}
		}
		var imported bool
		err = db.Update(func(tx database.Tx) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var err error
			imported, err = storeBlock(tx, block)
			return err
		})
		if err != nil {
			return stats, fmt.Errorf("store record %d: %w", stats.processed+1, err)
		}
		stats.processed++
		if imported {
			stats.imported++
		}
		if interval > 0 && time.Since(last) >= interval {
			cmd.cfg.log.Infof("Processed %d records (%d imported), last block %s",
				stats.processed, stats.imported, block.Hash())
			last = time.Now()
		}
	}
}

func (cmd *importCmd) Execute(args []string) error {
	if len(args) != 0 {
		return usageError("insecureimport takes no positional arguments")
	}
	if strings.TrimSpace(cmd.InFile) == "" {
		return usageError("a block input file is required")
	}
	if cmd.Progress < 0 || int64(cmd.Progress) > math.MaxInt64/int64(time.Second) {
		return usageError("progress must be a non-negative number of seconds within duration range")
	}
	target, err := cmd.cfg.target()
	if err != nil {
		return err
	}
	cmd.cfg.log.Warn("Testing only. Raw imports do not validate chain rules or build node chain state.")
	stats, err := cmd.importFile(target)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.cfg.out, "Processed a total of %d blocks (%d imported, %d already known)\n",
		stats.processed, stats.imported, stats.processed-stats.imported)
	return err
}
