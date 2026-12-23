// Copyright (c) 2013-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// importResults houses the stats and result as an import operation.
type importResults struct {
	blocksProcessed int64
	blocksImported  int64
	err             error
}

// blockImporter houses information about an ongoing import from a block data
// file to the block database.
type blockImporter struct {
	chain             *blockchain.BlockChain
	r                 io.Reader
	blocksProcessed   int64
	blocksImported    int64
	receivedLogBlocks int64
	receivedLogTx     int64
	lastHeight        int64
	lastBlockTime     time.Time
	lastLogTime       time.Time
}

// readBlock reads the next block from the input file.
func (bi *blockImporter) readBlock() ([]byte, error) {
	// The block file format is:
	//  <network> <block length> <serialized block>
	var net uint32
	err := binary.Read(bi.r, binary.LittleEndian, &net)
	if err != nil {
		if err != io.EOF {
			return nil, err
		}

		// No block and no error means there are no more blocks to read.
		return nil, nil
	}
	if net != uint32(activeNetParams.Net) {
		return nil, fmt.Errorf("network mismatch -- got %x, want %x",
			net, uint32(activeNetParams.Net))
	}

	// Read the block length and ensure it is sane.
	var blockLen uint32
	if err := binary.Read(bi.r, binary.LittleEndian, &blockLen); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	if blockLen == 0 {
		return nil, fmt.Errorf("empty block payload")
	}
	if blockLen > wire.MaxBlockPayload {
		return nil, fmt.Errorf("block payload of %d bytes is larger "+
			"than the max allowed %d bytes", blockLen,
			wire.MaxBlockPayload)
	}

	serializedBlock := make([]byte, blockLen)
	if _, err := io.ReadFull(bi.r, serializedBlock); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}

	return serializedBlock, nil
}

// processBlock potentially imports the block into the database.  It first
// deserializes the raw block while checking for errors.  Already known blocks
// are skipped and orphan blocks are considered errors.  Finally, it runs the
// block through the chain rules to ensure it follows all rules and matches
// up to the known checkpoint.  Returns whether the block was imported along
// with any potential errors.
func (bi *blockImporter) processBlock(serializedBlock []byte) (bool, error) {
	// Deserialize the block which includes checks for malformed blocks.
	block, err := btcutil.NewBlockFromBytes(serializedBlock)
	if err != nil {
		return false, err
	}

	// A frame must contain exactly one serialized block. Check before
	// skipping known hashes so a partial trailing record is never lost.
	if size := block.MsgBlock().SerializeSize(); size != len(serializedBlock) {
		return false, fmt.Errorf("block size %d does not match record length %d",
			size, len(serializedBlock))
	}

	// Update progress statistics.
	bi.lastBlockTime = block.MsgBlock().Header.Timestamp
	bi.receivedLogTx += int64(len(block.MsgBlock().Transactions))

	// Resume a stored block whose previous chain update did not finish.
	blockHash := block.Hash()
	needed, err := bi.chain.NeedsBlock(blockHash)
	if err != nil {
		return false, err
	}
	if !needed {
		// Side-chain and operator-detached records are known to the
		// node too. Only skip an existing prefix of the active chain.
		if !bi.chain.MainChainHasBlock(blockHash) {
			return false, fmt.Errorf("stored block %s is outside the active chain", blockHash)
		}
		return false, nil
	}

	// Bootstrap records are ordered. Reject a gap or side branch before
	// ProcessBlock can retain the record as an orphan or side-chain block.
	parent := block.MsgBlock().Header.PrevBlock
	best := bi.chain.BestSnapshot()
	if parent != best.Hash {
		return false, fmt.Errorf("block %v has parent %v, expected current tip %v",
			blockHash, parent, best.Hash)
	}

	// Unlike headers-first sync, the file has no prevalidated header
	// chain. Use normal block processing with the network checkpoints.
	isMainChain, isOrphan, err := bi.chain.ProcessBlock(block, blockchain.BFNone)
	if err != nil {
		return false, err
	}
	if !isMainChain {
		return false, fmt.Errorf("import file contains a block that "+
			"does not extend the main chain: %v", blockHash)
	}
	if isOrphan {
		return false, fmt.Errorf("import file contains an orphan "+
			"block: %v", blockHash)
	}

	return true, nil
}

// Keep read failures in the same queue as the records they follow. This
// lets the processor commit a complete prefix and report its first error.
type importRecord struct {
	data []byte
	err  error
}

func (bi *blockImporter) readHandler(queue chan<- importRecord, quit <-chan struct{}) {
	defer close(queue)
	for {
		select {
		case <-quit:
			return
		default:
		}

		data, err := bi.readBlock()
		if data == nil && err == nil {
			return
		}
		select {
		case queue <- importRecord{data: data, err: err}:
		case <-quit:
			return
		}
		if err != nil {
			return
		}
	}
}

// logProgress logs block progress as an information message.  In order to
// prevent spam, it limits logging to one message every cfg.Progress seconds
// with duration and totals included.
func (bi *blockImporter) logProgress() {
	if cfg.Progress == 0 {
		return
	}
	bi.receivedLogBlocks++

	now := time.Now()
	duration := now.Sub(bi.lastLogTime)
	if duration < time.Second*time.Duration(cfg.Progress) {
		return
	}

	// Truncate the duration to 10s of milliseconds.
	durationMillis := int64(duration / time.Millisecond)
	tDuration := 10 * time.Millisecond * time.Duration(durationMillis/10)

	// Log information about new block height.
	blockStr := "blocks"
	if bi.receivedLogBlocks == 1 {
		blockStr = "block"
	}
	txStr := "transactions"
	if bi.receivedLogTx == 1 {
		txStr = "transaction"
	}
	log.Infof("Processed %d %s in the last %s (%d %s, height %d, %s)",
		bi.receivedLogBlocks, blockStr, tDuration, bi.receivedLogTx,
		txStr, bi.lastHeight, bi.lastBlockTime)

	bi.receivedLogBlocks = 0
	bi.receivedLogTx = 0
	bi.lastLogTime = now
}

// Read ahead only on seekable input. A pipe may stay open indefinitely
// after an invalid record, so a speculative read could prevent us from
// joining the reader and returning the processing error.
func (bi *blockImporter) processRecords() error {
	r, ok := bi.r.(io.Seeker)
	if !ok {
		return bi.consume(bi.readBlock)
	}
	if _, err := r.Seek(0, io.SeekCurrent); err != nil {
		return bi.consume(bi.readBlock)
	}

	queue := make(chan importRecord, 2)
	quit := make(chan struct{})
	go bi.readHandler(queue, quit)
	defer func() {
		close(quit)
		for range queue {
		}
	}()

	return bi.consume(func() ([]byte, error) {
		record := <-queue
		return record.data, record.err
	})
}

// consume processes records in file order. A nil block with no error marks
// the end of both a closed queue and a synchronous input stream.
func (bi *blockImporter) consume(next func() ([]byte, error)) error {
	for {
		data, err := next()
		if err != nil {
			return fmt.Errorf("error reading from input file: %w", err)
		}
		if data == nil {
			return nil
		}
		bi.blocksProcessed++
		imported, err := bi.processBlock(data)
		if err != nil {
			return err
		}
		if imported {
			bi.blocksImported++
		}
		bi.lastHeight = int64(bi.chain.BestSnapshot().Height)
		bi.logProgress()
	}
}

// Import reads and processes blocks in parallel. It publishes one result
// after the final flush, including when a later record could not be imported.
func (bi *blockImporter) Import() <-chan *importResults {
	results := make(chan *importResults, 1)
	go func() {
		defer close(results)
		err := bi.processRecords()
		log.Info("Flushing blockchain caches to disk...")
		if flushErr := bi.chain.FlushUtxoCache(blockchain.FlushRequired); flushErr != nil {
			err = errors.Join(err, fmt.Errorf("flushing blockchain state: %w", flushErr))
		} else {
			log.Info("Done flushing blockchain caches to disk")
		}
		results <- &importResults{
			blocksProcessed: bi.blocksProcessed,
			blocksImported:  bi.blocksImported,
			err:             err,
		}
	}()
	return results
}

// newBlockImporter returns a new importer for the provided reader
// and database.
func newBlockImporter(db database.DB, r io.Reader) (*blockImporter, error) {
	// Create the transaction and address indexes if needed.
	//
	// CAUTION: the txindex needs to be first in the indexes array because
	// the addrindex uses data from the txindex during catchup.  If the
	// addrindex is run first, it may not have the transactions from the
	// current block indexed.
	var indexes []indexers.Indexer
	if cfg.TxIndex || cfg.AddrIndex {
		// Enable transaction index if address index is enabled since it
		// requires it.
		if !cfg.TxIndex {
			log.Infof("Transaction index enabled because it is " +
				"required by the address index")
			cfg.TxIndex = true
		} else {
			log.Info("Transaction index is enabled")
		}
		indexes = append(indexes, indexers.NewTxIndex(db))
	}
	if cfg.AddrIndex {
		log.Info("Address index is enabled")
		indexes = append(indexes, indexers.NewAddrIndex(db, activeNetParams))
	}

	// Create an index manager if any of the optional indexes are enabled.
	var indexManager blockchain.IndexManager
	if len(indexes) > 0 {
		indexManager = indexers.NewManager(db, indexes)
	}

	chain, err := blockchain.New(&blockchain.Config{
		DB:           db,
		ChainParams:  activeNetParams,
		Checkpoints:  activeNetParams.Checkpoints,
		TimeSource:   blockchain.NewMedianTime(),
		IndexManager: indexManager,
	})
	if err != nil {
		return nil, err
	}

	return &blockImporter{
		r:           r,
		chain:       chain,
		lastHeight:  int64(chain.BestSnapshot().Height),
		lastLogTime: time.Now(),
	}, nil
}
