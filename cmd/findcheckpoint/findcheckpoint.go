// Copyright (c) 2013-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
)

const blockDbNamePrefix = "blocks"

var (
	cfg *config
)

// loadBlockDB opens the block database and returns a handle to it.
func loadBlockDB() (database.DB, error) {
	// The database name is based on the database type.
	dbName := blockDbNamePrefix + "_" + cfg.DbType
	dbPath := filepath.Join(cfg.DataDir, dbName)
	fmt.Printf("Loading block database from '%s'\n", dbPath)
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
	fmt.Print("Searching for candidates")
	defer fmt.Println()

	candidates := make([]*chaincfg.Checkpoint, 0, cfg.NumCandidates)
	for height := newest; height >= first && len(candidates) < cfg.NumCandidates; height-- {
		if (newest-height)%progressInterval == 0 {
			fmt.Print(".")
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

// showCandidate display a checkpoint candidate using and output format
// determined by the configuration parameters.  The Go syntax output
// uses the format the btcchain code expects for checkpoints added to the list.
func showCandidate(candidateNum int, checkpoint *chaincfg.Checkpoint) {
	if cfg.UseGoOutput {
		fmt.Printf("Candidate %d -- {%d, newShaHashFromStr(\"%v\")},\n",
			candidateNum, checkpoint.Height, checkpoint.Hash)
		return
	}

	fmt.Printf("Candidate %d -- Height: %d, Hash: %v\n", candidateNum,
		checkpoint.Height, checkpoint.Hash)

}

func main() {
	// Load configuration and parse command line.
	tcfg, _, err := loadConfig()
	if err != nil {
		return
	}
	cfg = tcfg

	// Load the block database.
	db, err := loadBlockDB()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to load database:", err)
		return
	}
	defer db.Close()

	// Setup chain.  Ignore notifications since they aren't needed for this
	// util.
	chain, err := blockchain.New(&blockchain.Config{
		DB:          db,
		ChainParams: activeNetParams,
		Checkpoints: activeNetParams.Checkpoints,
		TimeSource:  blockchain.NewMedianTime(),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize chain: %v\n", err)
		return
	}

	// Get the latest block hash and height from the database and report
	// status.
	best := chain.BestSnapshot()
	fmt.Printf("Block database loaded with block height %d\n", best.Height)

	// Find checkpoint candidates.
	candidates, err := findCandidates(chain, &best.Hash)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Unable to identify candidates:", err)
		return
	}

	// No candidates.
	if len(candidates) == 0 {
		fmt.Println("No candidates found.")
		return
	}

	// Show the candidates.
	for i, checkpoint := range candidates {
		showCandidate(i+1, checkpoint)
	}
}
