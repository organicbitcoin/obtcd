// Copyright (c) 2013-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	flags "github.com/jessevdk/go-flags"
)

const blockDbNamePrefix = "blocks"

var (
	cfg *config
)

// progressOutput keeps stdout usable as Go source in --gooutput mode.
func progressOutput() *os.File {
	if cfg.UseGoOutput {
		return os.Stderr
	}
	return os.Stdout
}

// loadBlockDB opens the block database and returns a handle to it.
func loadBlockDB() (database.DB, error) {
	// The database name is based on the database type.
	dbName := blockDbNamePrefix + "_" + cfg.DbType
	dbPath := filepath.Join(cfg.DataDir, dbName)
	fmt.Fprintf(progressOutput(), "Loading block database from '%s'\n", dbPath)
	db, err := database.Open(cfg.DbType, dbPath, activeNetParams.Net)
	if err != nil {
		return nil, err
	}
	return db, nil
}

// candidateRange returns the inclusive heights worth checking. The first
// checkpoint may be any block after genesis. Subsequent checkpoints need
// enough distance from the last checkpoint as well as from the tip.
func candidateRange(tip int32, last *chaincfg.Checkpoint) (int32, int32, error) {
	const depth = blockchain.CheckpointConfirmations
	var prev int32
	if last != nil {
		prev = last.Height
	}
	// The next checkpoint might be beyond the representable height range.
	if int64(tip) < int64(prev)+depth {
		return 0, 0, fmt.Errorf("block database height %d is less than the "+
			"latest checkpoint height %d plus %d confirmations", tip, prev, depth)
	}
	first := int32(1)
	if last != nil {
		first = prev + depth
	}
	return first, tip - depth, nil
}

// findCandidates searches only confirmed blocks, newest first. Let
// IsCheckpointCandidate decide eligibility within the search range.
func findCandidates(chain *blockchain.BlockChain, latestHash *chainhash.Hash) ([]*chaincfg.Checkpoint, error) {
	tip, err := chain.BlockHeightByHash(latestHash)
	if err != nil {
		return nil, err
	}
	first, newest, err := candidateRange(tip, chain.LatestCheckpoint())
	if err != nil || newest < first {
		return nil, err
	}

	progressInterval := (newest-first+1)/100 + 1
	fmt.Fprint(progressOutput(), "Searching for candidates")
	defer fmt.Fprintln(progressOutput())

	candidates := make([]*chaincfg.Checkpoint, 0, cfg.NumCandidates)
	for height := newest; height >= first && len(candidates) < cfg.NumCandidates; height-- {
		if (newest-height)%progressInterval == 0 {
			fmt.Fprint(progressOutput(), ".")
		}
		block, err := chain.BlockByHeight(height)
		if err != nil {
			return nil, err
		}
		ok, err := chain.IsCheckpointCandidate(block)
		if err != nil {
			return nil, err
		}
		if ok {
			candidates = append(candidates, &chaincfg.Checkpoint{Height: height, Hash: block.Hash()})
		}
	}
	return candidates, nil
}

// showCandidate prints a numbered candidate or a chaincfg.Checkpoints entry.
func showCandidate(candidateNum int, checkpoint *chaincfg.Checkpoint) error {
	if cfg.UseGoOutput {
		_, err := fmt.Printf("{%d, newHashFromStr(\"%v\")},\n",
			checkpoint.Height, checkpoint.Hash)
		return err
	}
	_, err := fmt.Printf("Candidate %d -- Height: %d, Hash: %v\n", candidateNum,
		checkpoint.Height, checkpoint.Hash)
	return err
}

// realMain closes the database before main sets the exit status.
func realMain() (err error) {
	tcfg, _, err := loadConfig()
	if err != nil {
		if e, ok := err.(*flags.Error); ok && e.Type == flags.ErrHelp {
			return nil
		}
		return err
	}
	cfg = tcfg
	db, err := loadBlockDB()
	if err != nil {
		return fmt.Errorf("failed to load database: %w", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to close database: %w", closeErr))
		}
	}()

	chain, err := blockchain.New(&blockchain.Config{
		DB:          db,
		ChainParams: activeNetParams,
		Checkpoints: activeNetParams.Checkpoints,
		TimeSource:  blockchain.NewMedianTime(),
	})
	if err != nil {
		return fmt.Errorf("failed to initialize chain: %w", err)
	}

	best := chain.BestSnapshot()
	fmt.Fprintf(progressOutput(), "Block database loaded with block height %d\n", best.Height)
	candidates, err := findCandidates(chain, &best.Hash)
	if err != nil {
		return fmt.Errorf("unable to identify candidates: %w", err)
	}
	if len(candidates) == 0 {
		fmt.Fprintln(progressOutput(), "No candidates found.")
		return nil
	}
	for i, checkpoint := range candidates {
		if err := showCandidate(i+1, checkpoint); err != nil {
			return fmt.Errorf("failed to print candidate: %w", err)
		}
	}
	return nil
}

func main() {
	if err := realMain(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
