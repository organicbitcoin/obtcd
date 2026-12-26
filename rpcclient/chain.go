// Copyright (c) 2014-2017 The btcsuite developers
// Copyright (c) 2015-2017 The Decred developers
// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/internal/rpcwire"
	"github.com/btcsuite/btcd/wire"
)

// RPC results contain full-width identifiers. The general-purpose hash
// parser also accepts abbreviated user input, including the empty string.
func decodeChainHash(value string) (*chainhash.Hash, error) {
	if len(value) != chainhash.MaxHashStringSize {
		return nil, fmt.Errorf("invalid RPC hash length %d", len(value))
	}
	return chainhash.NewHashFromStr(value)
}

func receiveHash(future chan *Response) (*chainhash.Hash, error) {
	res, err := ReceiveFuture(future)
	if err != nil {
		return nil, err
	}
	var value string
	if err := json.Unmarshal(res, &value); err != nil {
		return nil, err
	}
	return decodeChainHash(value)
}

func decodeHashes(ids []string, method string) ([]*chainhash.Hash, error) {
	hashes := make([]*chainhash.Hash, len(ids))
	for i, id := range ids {
		hash, err := decodeChainHash(id)
		if err != nil {
			return nil, fmt.Errorf("%s entry %d: %w", method, i, err)
		}
		hashes[i] = hash
	}
	return hashes, nil
}

// FutureGetBestBlockHashResult is a future promise to deliver the result of a
// GetBestBlockAsync RPC invocation (or an applicable error).
type FutureGetBestBlockHashResult chan *Response

// Receive waits for the Response promised by the future and returns the hash of
// the best block in the longest block chain.
func (r FutureGetBestBlockHashResult) Receive() (*chainhash.Hash, error) {
	return receiveHash(r)
}

// GetBestBlockHashAsync returns an instance of a type that can be used to get
// the result of the RPC at some future time by invoking the Receive function on
// the returned instance.
//
// See GetBestBlockHash for the blocking version and more details.
func (c *Client) GetBestBlockHashAsync() FutureGetBestBlockHashResult {
	cmd := btcjson.NewGetBestBlockHashCmd()
	return c.SendCmd(cmd)
}

// GetBestBlockHash returns the hash of the best block in the longest block
// chain.
func (c *Client) GetBestBlockHash() (*chainhash.Hash, error) {
	return c.GetBestBlockHashAsync().Receive()
}

// legacyGetBlockRequest constructs and sends a legacy getblock request which
// uses separate flags for block and transaction verbosity.
func (c *Client) legacyGetBlockRequest(hash string, verbose,
	verboseTx bool) ([]byte, error) {

	hashJSON, err := json.Marshal(hash)
	if err != nil {
		return nil, err
	}
	verboseJSON, err := json.Marshal(btcjson.Bool(verbose))
	if err != nil {
		return nil, err
	}
	verboseTxJSON, err := json.Marshal(btcjson.Bool(verboseTx))
	if err != nil {
		return nil, err
	}
	// Receive is already processing a submitted batch. Queueing this
	// fallback in the next batch would require another Send to unblock it.
	return c.rawRequestAsync("getblock", []json.RawMessage{
		hashJSON, verboseJSON, verboseTxJSON,
	}, false).Receive()
}

// waitForGetBlockRes waits for the Response of a getblock request. If the
// Response indicates an invalid parameter was provided, a legacy style of the
// request is resent and its Response is returned instead.
func (c *Client) waitForGetBlockRes(respChan chan *Response, hash string,
	verbose, verboseTx bool) ([]byte, error) {

	res, err := ReceiveFuture(respChan)

	// If we receive an invalid parameter error, then we may be
	// communicating with a btcd node which only understands the legacy
	// request, so we'll try that.
	if err, ok := err.(*btcjson.RPCError); ok &&
		err.Code == btcjson.ErrRPCInvalidParams.Code {
		return c.legacyGetBlockRequest(hash, verbose, verboseTx)
	}

	// Otherwise, we can return the Response as is.
	return res, err
}

// FutureGetBlockResult is a future promise to deliver the result of a
// GetBlockAsync RPC invocation (or an applicable error).
type FutureGetBlockResult struct {
	client   *Client
	hash     string
	Response chan *Response
}

// Receive waits for the Response promised by the future and returns the raw
// block requested from the server given its hash.
func (r FutureGetBlockResult) Receive() (*wire.MsgBlock, error) {
	res, err := r.client.waitForGetBlockRes(r.Response, r.hash, false, false)
	if err != nil {
		return nil, err
	}

	// Unmarshal result as a string.
	var blockHex string
	err = json.Unmarshal(res, &blockHex)
	if err != nil {
		return nil, err
	}

	// Decode the serialized block hex to raw bytes.
	serializedBlock, err := hex.DecodeString(blockHex)
	if err != nil {
		return nil, err
	}

	// Deserialize the block and return it.
	var msgBlock wire.MsgBlock
	reader := bytes.NewReader(serializedBlock)
	err = msgBlock.Deserialize(reader)
	if err != nil {
		return nil, err
	}
	if reader.Len() != 0 {
		return nil, fmt.Errorf("getblock returned %d trailing bytes", reader.Len())
	}
	if len(msgBlock.Transactions) == 0 {
		return nil, errors.New("getblock returned a block without transactions")
	}
	if r.hash != "" && msgBlock.BlockHash().String() != r.hash {
		return nil, fmt.Errorf("getblock returned a different block than %s", r.hash)
	}
	return &msgBlock, nil
}

func checkBlockResultHash(value, requested string) error {
	hash, err := decodeChainHash(value)
	if err != nil {
		return err
	}
	if requested != "" && !strings.EqualFold(hash.String(), requested) {
		return fmt.Errorf("received a different block than %s", requested)
	}
	return nil
}

// GetBlockAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See GetBlock for the blocking version and more details.
func (c *Client) GetBlockAsync(blockHash *chainhash.Hash) FutureGetBlockResult {
	hash := ""
	if blockHash != nil {
		hash = blockHash.String()
	}

	cmd := btcjson.NewGetBlockCmd(hash, btcjson.Int(0))
	return FutureGetBlockResult{
		client:   c,
		hash:     hash,
		Response: c.SendCmd(cmd),
	}
}

// GetBlock returns a raw block from the server given its hash.
//
// See GetBlockVerbose to retrieve a data structure with information about the
// block instead.
func (c *Client) GetBlock(blockHash *chainhash.Hash) (*wire.MsgBlock, error) {
	return c.GetBlockAsync(blockHash).Receive()
}

// FutureGetBlockVerboseResult is a future promise to deliver the result of a
// GetBlockVerboseAsync RPC invocation (or an applicable error).
type FutureGetBlockVerboseResult struct {
	client   *Client
	hash     string
	Response chan *Response
}

// Receive waits for the Response promised by the future and returns the data
// structure from the server with information about the requested block.
func (r FutureGetBlockVerboseResult) Receive() (*btcjson.GetBlockVerboseResult, error) {
	res, err := r.client.waitForGetBlockRes(r.Response, r.hash, true, false)
	if err != nil {
		return nil, err
	}

	// Unmarshal the raw result into a BlockResult.
	var blockResult btcjson.GetBlockVerboseResult
	err = json.Unmarshal(res, &blockResult)
	if err != nil {
		return nil, err
	}
	if err := checkBlockResultHash(blockResult.Hash, r.hash); err != nil {
		return nil, err
	}
	if len(blockResult.Tx) == 0 {
		return nil, errors.New("getblock returned no transaction IDs")
	}
	for i, txid := range blockResult.Tx {
		if _, err := decodeChainHash(txid); err != nil {
			return nil, fmt.Errorf("getblock tx[%d]: %w", i, err)
		}
	}
	return &blockResult, nil
}

// GetBlockVerboseAsync returns an instance of a type that can be used to get
// the result of the RPC at some future time by invoking the Receive function on
// the returned instance.
//
// See GetBlockVerbose for the blocking version and more details.
func (c *Client) GetBlockVerboseAsync(blockHash *chainhash.Hash) FutureGetBlockVerboseResult {
	hash := ""
	if blockHash != nil {
		hash = blockHash.String()
	}
	// From the bitcoin-cli getblock documentation:
	// "If verbosity is 1, returns an Object with information about block ."
	cmd := btcjson.NewGetBlockCmd(hash, btcjson.Int(1))
	return FutureGetBlockVerboseResult{
		client:   c,
		hash:     hash,
		Response: c.SendCmd(cmd),
	}
}

// GetBlockVerbose returns a data structure from the server with information
// about a block given its hash.
//
// See GetBlockVerboseTx to retrieve transaction data structures as well.
// See GetBlock to retrieve a raw block instead.
func (c *Client) GetBlockVerbose(blockHash *chainhash.Hash) (*btcjson.GetBlockVerboseResult, error) {
	return c.GetBlockVerboseAsync(blockHash).Receive()
}

// FutureGetBlockVerboseTxResult is a future promise to deliver the result of a
// GetBlockVerboseTxResult RPC invocation (or an applicable error).
type FutureGetBlockVerboseTxResult struct {
	client   *Client
	hash     string
	Response chan *Response
}

// Receive waits for the Response promised by the future and returns a verbose
// version of the block including detailed information about its transactions.
func (r FutureGetBlockVerboseTxResult) Receive() (*btcjson.GetBlockVerboseTxResult, error) {
	res, err := r.client.waitForGetBlockRes(r.Response, r.hash, true, true)
	if err != nil {
		return nil, err
	}

	var blockResult btcjson.GetBlockVerboseTxResult
	err = json.Unmarshal(res, &blockResult)
	if err != nil {
		return nil, err
	}
	if err := checkBlockResultHash(blockResult.Hash, r.hash); err != nil {
		return nil, err
	}

	// Core uses tx, while obtcd and older backends return rawtx.
	if len(blockResult.Tx) == 0 && len(blockResult.RawTx) == 0 {
		return nil, errors.New("getblock returned no transaction details")
	}
	for _, entries := range [][]btcjson.TxRawResult{blockResult.Tx, blockResult.RawTx} {
		for i := range entries {
			if err := checkTxDetails(&entries[i], ""); err != nil {
				return nil, fmt.Errorf("getblock transaction %d: %w", i, err)
			}
			if parent := entries[i].BlockHash; parent != "" && !strings.EqualFold(parent, blockResult.Hash) {
				return nil, fmt.Errorf("getblock transaction %d belongs to another block", i)
			}
		}
	}
	return &blockResult, nil
}

// GetBlockVerboseTxAsync returns an instance of a type that can be used to get
// the result of the RPC at some future time by invoking the Receive function on
// the returned instance.
//
// See GetBlockVerboseTx or the blocking version and more details.
func (c *Client) GetBlockVerboseTxAsync(blockHash *chainhash.Hash) FutureGetBlockVerboseTxResult {
	hash := ""
	if blockHash != nil {
		hash = blockHash.String()
	}

	// From the bitcoin-cli getblock documentation:
	//
	// If verbosity is 2, returns an Object with information about block
	// and information about each transaction.
	cmd := btcjson.NewGetBlockCmd(hash, btcjson.Int(2))
	return FutureGetBlockVerboseTxResult{
		client:   c,
		hash:     hash,
		Response: c.SendCmd(cmd),
	}
}

// GetBlockVerboseTx returns a data structure from the server with information
// about a block and its transactions given its hash.
//
// See GetBlockVerbose if only transaction hashes are preferred.
// See GetBlock to retrieve a raw block instead.
func (c *Client) GetBlockVerboseTx(blockHash *chainhash.Hash) (*btcjson.GetBlockVerboseTxResult, error) {
	return c.GetBlockVerboseTxAsync(blockHash).Receive()
}

// FutureGetBlockCountResult is a future promise to deliver the result of a
// GetBlockCountAsync RPC invocation (or an applicable error).
type FutureGetBlockCountResult chan *Response

// Receive waits for the Response promised by the future and returns the height
// of the most-work fully-validated chain. The genesis block has height 0.
func (r FutureGetBlockCountResult) Receive() (int64, error) {
	res, err := ReceiveFuture(r)
	if err != nil {
		return 0, err
	}

	// A null count must not look like the valid genesis height.
	var count *int64
	err = json.Unmarshal(res, &count)
	if err != nil {
		return 0, err
	}
	if count == nil || *count < 0 {
		return 0, fmt.Errorf("getblockcount returned a missing or negative height")
	}
	return *count, nil
}

// GetBlockCountAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See GetBlockCount for the blocking version and more details.
func (c *Client) GetBlockCountAsync() FutureGetBlockCountResult {
	cmd := btcjson.NewGetBlockCountCmd()
	return c.SendCmd(cmd)
}

// GetBlockCount returns the height of the most-work fully-validated chain.
// The genesis block has height 0.
func (c *Client) GetBlockCount() (int64, error) {
	return c.GetBlockCountAsync().Receive()
}

// FutureGetChainTxStatsResult is a future promise to deliver the result of a
// GetChainTxStatsAsync RPC invocation (or an applicable error).
type FutureGetChainTxStatsResult chan *Response

// Receive waits for the Response promised by the future and returns transaction statistics
func (r FutureGetChainTxStatsResult) Receive() (*btcjson.GetChainTxStatsResult, error) {
	reply, err := receiveResponse(r)
	if err != nil {
		return nil, err
	}
	stats, err := decodeJSON[*btcjson.GetChainTxStatsResult](reply.result, "time", "txcount", "window_block_count")
	if err != nil {
		return nil, err
	}
	if stats.TxCount < 0 || stats.WindowBlockCount < 0 || stats.WindowFinalBlockHeight < 0 ||
		stats.WindowTxCount < 0 || int64(stats.WindowTxCount) > stats.TxCount {
		return nil, errors.New("inconsistent chain transaction statistics")
	}
	if want := reply.requestedCount; want != nil && int64(stats.WindowBlockCount) != *want {
		return nil, fmt.Errorf("received statistics for a %d-block window, requested %d", stats.WindowBlockCount, *want)
	}
	if stats.WindowFinalBlockHash != "" {
		if err := checkBlockResultHash(stats.WindowFinalBlockHash, reply.requestedHash); err != nil {
			return nil, err
		}
	}
	return stats, nil
}

// GetChainTxStatsAsync returns an instance of a type that can be used to get
// the result of the RPC at some future time by invoking the Receive function on
// the returned instance.
//
// See GetChainTxStats for the blocking version and more details.
func (c *Client) GetChainTxStatsAsync() FutureGetChainTxStatsResult {
	cmd := btcjson.NewGetChainTxStatsCmd(nil, nil)
	return c.SendCmd(cmd)
}

// GetChainTxStatsNBlocksAsync returns an instance of a type that can be used to get
// the result of the RPC at some future time by invoking the Receive function on
// the returned instance.
//
// See GetChainTxStatsNBlocks for the blocking version and more details.
func (c *Client) GetChainTxStatsNBlocksAsync(nBlocks int32) FutureGetChainTxStatsResult {
	cmd := btcjson.NewGetChainTxStatsCmd(&nBlocks, nil)
	return c.SendCmd(cmd)
}

// GetChainTxStatsNBlocksBlockHashAsync returns an instance of a type that can be used to get
// the result of the RPC at some future time by invoking the Receive function on
// the returned instance.
//
// See GetChainTxStatsNBlocksBlockHash for the blocking version and more details.
func (c *Client) GetChainTxStatsNBlocksBlockHashAsync(nBlocks int32, blockHash chainhash.Hash) FutureGetChainTxStatsResult {
	hash := blockHash.String()
	cmd := btcjson.NewGetChainTxStatsCmd(&nBlocks, &hash)
	return c.SendCmd(cmd)
}

// GetChainTxStats returns statistics about the total number and rate of transactions in the chain.
//
// Size of the window is one month and it ends at chain tip.
func (c *Client) GetChainTxStats() (*btcjson.GetChainTxStatsResult, error) {
	return c.GetChainTxStatsAsync().Receive()
}

// GetChainTxStatsNBlocks returns statistics about the total number and rate of transactions in the chain.
//
// The argument specifies size of the window in number of blocks. The window ends at chain tip.
func (c *Client) GetChainTxStatsNBlocks(nBlocks int32) (*btcjson.GetChainTxStatsResult, error) {
	return c.GetChainTxStatsNBlocksAsync(nBlocks).Receive()
}

// GetChainTxStatsNBlocksBlockHash returns statistics about the total number and rate of transactions in the chain.
//
// First argument specifies size of the window in number of blocks.
// Second argument is the hash of the block that ends the window.
func (c *Client) GetChainTxStatsNBlocksBlockHash(nBlocks int32, blockHash chainhash.Hash) (*btcjson.GetChainTxStatsResult, error) {
	return c.GetChainTxStatsNBlocksBlockHashAsync(nBlocks, blockHash).Receive()
}

// FutureGetDifficultyResult is a future promise to deliver the result of a
// GetDifficultyAsync RPC invocation (or an applicable error).
type FutureGetDifficultyResult chan *Response

// Receive waits for the Response promised by the future and returns the
// proof-of-work difficulty as a multiple of the minimum difficulty.
func (r FutureGetDifficultyResult) Receive() (float64, error) {
	return receiveJSON[float64](r)
}

// GetDifficultyAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See GetDifficulty for the blocking version and more details.
func (c *Client) GetDifficultyAsync() FutureGetDifficultyResult {
	cmd := btcjson.NewGetDifficultyCmd()
	return c.SendCmd(cmd)
}

// GetDifficulty returns the proof-of-work difficulty as a multiple of the
// minimum difficulty.
func (c *Client) GetDifficulty() (float64, error) {
	return c.GetDifficultyAsync().Receive()
}

// FutureGetBlockChainInfoResult is a promise to deliver the result of a
// GetBlockChainInfoAsync RPC invocation (or an applicable error).
type FutureGetBlockChainInfoResult struct {
	client   *Client
	Response chan *Response
}

// Receive waits for the response and returns chain information in the
// softfork format used by the connected backend.
func (r FutureGetBlockChainInfoResult) Receive() (*btcjson.GetBlockChainInfoResult, error) {
	info, err := receiveJSON[*btcjson.GetBlockChainInfoResult](r.Response)
	if err != nil {
		return nil, err
	}
	version, err := r.client.BackendVersion()
	if err != nil {
		return nil, err
	}

	// Older nodes may omit softforks but still send bip9_softforks.
	// Keep the expected container available even in that case.
	if version.SupportUnifiedSoftForks() {
		if info.SoftForks != nil && info.SoftForks.SoftForks != nil {
			return nil, fmt.Errorf("expected a unified softforks object")
		}
		if info.UnifiedSoftForks == nil {
			info.UnifiedSoftForks = &btcjson.UnifiedSoftForks{}
		}
	} else {
		if info.UnifiedSoftForks != nil {
			return nil, fmt.Errorf("expected a legacy softforks array")
		}
		if info.SoftForks == nil {
			info.SoftForks = &btcjson.SoftForks{}
		}
	}
	return info, nil
}

// GetBlockChainInfoAsync returns an instance of a type that can be used to get
// the result of the RPC at some future time by invoking the Receive function
// on the returned instance.
//
// See GetBlockChainInfo for the blocking version and more details.
func (c *Client) GetBlockChainInfoAsync() FutureGetBlockChainInfoResult {
	cmd := btcjson.NewGetBlockChainInfoCmd()
	return FutureGetBlockChainInfoResult{
		client:   c,
		Response: c.SendCmd(cmd),
	}
}

// GetBlockChainInfo returns information related to the processing state of
// various chain-specific details such as the current difficulty from the tip
// of the main chain.
func (c *Client) GetBlockChainInfo() (*btcjson.GetBlockChainInfoResult, error) {
	return c.GetBlockChainInfoAsync().Receive()
}

// An empty filter still includes its element count (00).
func decodeFilter(s string) ([]byte, error) {
	if s == "" {
		return nil, fmt.Errorf("missing serialized filter")
	}
	return hex.DecodeString(s)
}

// FutureGetBlockFilterResult is a future promise to deliver the result of a
// GetBlockFilterAsync RPC invocation (or an applicable error).
type FutureGetBlockFilterResult chan *Response

// Receive waits for the Response promised by the future and returns block filter
// result provided by the server.
func (r FutureGetBlockFilterResult) Receive() (*btcjson.GetBlockFilterResult, error) {
	result, err := receiveJSON[*btcjson.GetBlockFilterResult](r)
	if err != nil {
		return nil, err
	}
	if _, err := decodeChainHash(result.Header); err != nil {
		return nil, err
	}
	if _, err := decodeFilter(result.Filter); err != nil {
		return nil, err
	}
	return result, nil
}

// GetBlockFilterAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See GetBlockFilter for the blocking version and more details.
func (c *Client) GetBlockFilterAsync(blockHash chainhash.Hash, filterType *btcjson.FilterTypeName) FutureGetBlockFilterResult {
	hash := blockHash.String()

	cmd := btcjson.NewGetBlockFilterCmd(hash, filterType)
	return c.SendCmd(cmd)
}

// GetBlockFilter retrieves a BIP0157 content filter for a particular block.
func (c *Client) GetBlockFilter(blockHash chainhash.Hash, filterType *btcjson.FilterTypeName) (*btcjson.GetBlockFilterResult, error) {
	return c.GetBlockFilterAsync(blockHash, filterType).Receive()
}

// FutureGetBlockHashResult is a future promise to deliver the result of a
// GetBlockHashAsync RPC invocation (or an applicable error).
type FutureGetBlockHashResult chan *Response

// Receive waits for the Response promised by the future and returns the hash of
// the block in the best block chain at the given height.
func (r FutureGetBlockHashResult) Receive() (*chainhash.Hash, error) {
	return receiveHash(r)
}

// GetBlockHashAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See GetBlockHash for the blocking version and more details.
func (c *Client) GetBlockHashAsync(blockHeight int64) FutureGetBlockHashResult {
	cmd := btcjson.NewGetBlockHashCmd(blockHeight)
	return c.SendCmd(cmd)
}

// GetBlockHash returns the hash of the block in the best block chain at the
// given height.
func (c *Client) GetBlockHash(blockHeight int64) (*chainhash.Hash, error) {
	return c.GetBlockHashAsync(blockHeight).Receive()
}

// FutureGetBlockHeaderResult is a future promise to deliver the result of a
// GetBlockHeaderAsync RPC invocation (or an applicable error).
type FutureGetBlockHeaderResult chan *Response

// Receive waits for the Response promised by the future and returns the
// blockheader requested from the server given its hash.
func (r FutureGetBlockHeaderResult) Receive() (*wire.BlockHeader, error) {
	reply, err := receiveResponse(r)
	if err != nil {
		return nil, err
	}
	encoded, err := decodeJSON[string](reply.result)
	if err != nil {
		return nil, err
	}
	var header wire.BlockHeader
	if err := decodeBlockHeader(encoded, &header); err != nil {
		return nil, err
	}
	if reply.requestedHash != "" && header.BlockHash().String() != reply.requestedHash {
		return nil, fmt.Errorf("getblockheader returned a different header than %s", reply.requestedHash)
	}
	return &header, nil
}

func decodeBlockHeader(value string, header *wire.BlockHeader) error {
	if len(value) != hex.EncodedLen(wire.MaxBlockHeaderPayload) {
		return fmt.Errorf("invalid RPC block header hex length %d", len(value))
	}
	serialized, err := hex.DecodeString(value)
	if err != nil {
		return err
	}
	return header.Deserialize(bytes.NewReader(serialized))
}

// GetBlockHeaderAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See GetBlockHeader for the blocking version and more details.
func (c *Client) GetBlockHeaderAsync(blockHash *chainhash.Hash) FutureGetBlockHeaderResult {
	hash := ""
	if blockHash != nil {
		hash = blockHash.String()
	}

	cmd := btcjson.NewGetBlockHeaderCmd(hash, btcjson.Bool(false))
	return c.SendCmd(cmd)
}

// GetBlockHeader returns the blockheader from the server given its hash.
//
// See GetBlockHeaderVerbose to retrieve a data structure with information about the
// block instead.
func (c *Client) GetBlockHeader(blockHash *chainhash.Hash) (*wire.BlockHeader, error) {
	return c.GetBlockHeaderAsync(blockHash).Receive()
}

// FutureGetBlockHeaderVerboseResult is a future promise to deliver the result of a
// GetBlockAsync RPC invocation (or an applicable error).
type FutureGetBlockHeaderVerboseResult chan *Response

// Receive waits for the Response promised by the future and returns the
// data structure of the blockheader requested from the server given its hash.
func (r FutureGetBlockHeaderVerboseResult) Receive() (*btcjson.GetBlockHeaderVerboseResult, error) {
	reply, err := receiveResponse(r)
	if err != nil {
		return nil, err
	}
	header, err := decodeJSON[*btcjson.GetBlockHeaderVerboseResult](reply.result)
	if err != nil {
		return nil, err
	}
	if err := checkBlockResultHash(header.Hash, reply.requestedHash); err != nil {
		return nil, err
	}
	return header, nil
}

// GetBlockHeaderVerboseAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See GetBlockHeader for the blocking version and more details.
func (c *Client) GetBlockHeaderVerboseAsync(blockHash *chainhash.Hash) FutureGetBlockHeaderVerboseResult {
	hash := ""
	if blockHash != nil {
		hash = blockHash.String()
	}

	cmd := btcjson.NewGetBlockHeaderCmd(hash, btcjson.Bool(true))
	return c.SendCmd(cmd)
}

// GetBlockHeaderVerbose returns a data structure with information about the
// blockheader from the server given its hash.
//
// See GetBlockHeader to retrieve a blockheader instead.
func (c *Client) GetBlockHeaderVerbose(blockHash *chainhash.Hash) (*btcjson.GetBlockHeaderVerboseResult, error) {
	return c.GetBlockHeaderVerboseAsync(blockHash).Receive()
}

// FutureGetChainTipsResult is a future promise to deliver the result of a
// GetChainTips RPC invocation (or an applicable error).
type FutureGetChainTipsResult chan *Response

// Receive waits for the Response promised by the future and returns the
// data structure of all the chain tips the node is aware of.
func (r FutureGetChainTipsResult) Receive() ([]*btcjson.GetChainTipsResult, error) {
	rows, err := receiveJSON[[]json.RawMessage](r)
	if err != nil {
		return nil, err
	}
	tips := make([]*btcjson.GetChainTipsResult, len(rows))
	seen := make(map[chainhash.Hash]struct{}, len(rows))
	active := 0
	for i, row := range rows {
		tip, err := decodeJSON[*btcjson.GetChainTipsResult](row, "height", "branchlen")
		if err != nil {
			return nil, fmt.Errorf("chain tip %d: %w", i, err)
		}
		hash, err := decodeChainHash(tip.Hash)
		if err != nil {
			return nil, fmt.Errorf("chain tip %d: %w", i, err)
		}
		if _, ok := seen[*hash]; ok {
			return nil, fmt.Errorf("duplicate chain tip %d", i)
		}
		seen[*hash] = struct{}{}
		// Branch length measures the distance back to the active chain.
		if tip.BranchLen < 0 || tip.BranchLen > tip.Height || tip.Status == "" ||
			(tip.Status == "active") != (tip.BranchLen == 0) {
			return nil, fmt.Errorf("invalid chain tip %d", i)
		}
		if tip.Status == "active" {
			active++
		}
		tips[i] = tip
	}
	if active != 1 {
		return nil, fmt.Errorf("getchaintips returned %d active tips", active)
	}
	return tips, nil
}

// GetChainTipsAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See GetChainTips for the blocking version and more details.
func (c *Client) GetChainTipsAsync() FutureGetChainTipsResult {
	cmd := btcjson.NewGetChainTipsCmd()
	return c.SendCmd(cmd)
}

// GetChainTips returns a slice of data structure with information about all the
// current chain tips that this node is aware of.
func (c *Client) GetChainTips() ([]*btcjson.GetChainTipsResult, error) {
	return c.GetChainTipsAsync().Receive()
}

// FutureGetMempoolInfoResult delivers the aggregate mempool counters.
type FutureGetMempoolInfoResult chan *Response

// Receive waits for the aggregate transaction count and serialized size.
func (r FutureGetMempoolInfoResult) Receive() (*btcjson.GetMempoolInfoResult, error) {
	info, err := receiveJSON[*btcjson.GetMempoolInfoResult](r, "size", "bytes")
	if err != nil {
		return nil, err
	}
	if info.Size < 0 || info.Bytes < 0 {
		return nil, fmt.Errorf("negative mempool count or size")
	}
	return info, nil
}

// GetMempoolInfoAsync requests the current mempool statistics.
func (c *Client) GetMempoolInfoAsync() FutureGetMempoolInfoResult {
	return c.SendCmd(btcjson.NewGetMempoolInfoCmd())
}

// GetMempoolInfo returns the number of transactions and their total size
// without downloading a list of transaction identifiers.
func (c *Client) GetMempoolInfo() (*btcjson.GetMempoolInfoResult, error) {
	return c.GetMempoolInfoAsync().Receive()
}

// Older backends provide serialized size, newer ones may provide only
// virtual size. Either distinguishes a real entry from a null map value.
func validateMempoolEntry(size, vsize int32, weight, height int64, depends []string) error {
	if size < 0 || vsize < 0 || (size == 0 && vsize == 0) || weight < 0 || height < 0 {
		return fmt.Errorf("invalid mempool entry size, weight or height")
	}
	for i, parent := range depends {
		if _, err := decodeChainHash(parent); err != nil {
			return fmt.Errorf("mempool dependency %d: %w", i, err)
		}
	}
	return nil
}

// FutureGetMempoolEntryResult is a future promise to deliver the result of a
// GetMempoolEntryAsync RPC invocation (or an applicable error).
type FutureGetMempoolEntryResult chan *Response

// Receive waits for the Response promised by the future and returns a data
// structure with information about the transaction in the memory pool given
// its hash.
func (r FutureGetMempoolEntryResult) Receive() (*btcjson.GetMempoolEntryResult, error) {
	entry, err := receiveJSON[*btcjson.GetMempoolEntryResult](r)
	if err != nil {
		return nil, err
	}
	if err := validateMempoolEntry(entry.Size, entry.VSize, entry.Weight, entry.Height, entry.Depends); err != nil {
		return nil, err
	}
	if entry.WTxId != "" {
		if _, err := decodeChainHash(entry.WTxId); err != nil {
			return nil, fmt.Errorf("mempool entry wtxid: %w", err)
		}
	}
	return entry, nil
}

// GetMempoolEntryAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See GetMempoolEntry for the blocking version and more details.
func (c *Client) GetMempoolEntryAsync(txHash string) FutureGetMempoolEntryResult {
	cmd := btcjson.NewGetMempoolEntryCmd(txHash)
	return c.SendCmd(cmd)
}

// GetMempoolEntry returns a data structure with information about the
// transaction in the memory pool given its hash.
func (c *Client) GetMempoolEntry(txHash string) (*btcjson.GetMempoolEntryResult, error) {
	return c.GetMempoolEntryAsync(txHash).Receive()
}

// FutureGetRawMempoolResult is a future promise to deliver the result of a
// GetRawMempoolAsync RPC invocation (or an applicable error).
type FutureGetRawMempoolResult chan *Response

// Receive waits for the Response promised by the future and returns the hashes
// of all transactions in the memory pool.
func (r FutureGetRawMempoolResult) Receive() ([]*chainhash.Hash, error) {
	ids, err := receiveJSON[[]string](r)
	if err != nil {
		return nil, err
	}
	return decodeHashes(ids, "getrawmempool")
}

// GetRawMempoolAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See GetRawMempool for the blocking version and more details.
func (c *Client) GetRawMempoolAsync() FutureGetRawMempoolResult {
	cmd := btcjson.NewGetRawMempoolCmd(btcjson.Bool(false))
	return c.SendCmd(cmd)
}

// GetRawMempool returns the hashes of all transactions in the memory pool.
//
// See GetRawMempoolVerbose to retrieve data structures with information about
// the transactions instead.
func (c *Client) GetRawMempool() ([]*chainhash.Hash, error) {
	return c.GetRawMempoolAsync().Receive()
}

// FutureGetRawMempoolVerboseResult is a future promise to deliver the result of
// a GetRawMempoolVerboseAsync RPC invocation (or an applicable error).
type FutureGetRawMempoolVerboseResult chan *Response

// Receive waits for the Response promised by the future and returns a map of
// transaction hashes to an associated data structure with information about the
// transaction for all transactions in the memory pool.
func (r FutureGetRawMempoolVerboseResult) Receive() (map[string]btcjson.GetRawMempoolVerboseResult, error) {
	items, err := receiveJSON[map[string]btcjson.GetRawMempoolVerboseResult](r)
	if err != nil {
		return nil, err
	}
	for id, entry := range items {
		if _, err := decodeChainHash(id); err != nil {
			return nil, fmt.Errorf("getrawmempool entry: %w", err)
		}
		if err := validateMempoolEntry(entry.Size, entry.Vsize, int64(entry.Weight), entry.Height, entry.Depends); err != nil {
			return nil, fmt.Errorf("getrawmempool entry %s: %w", id, err)
		}
	}
	return items, nil
}

// GetRawMempoolVerboseAsync returns an instance of a type that can be used to
// get the result of the RPC at some future time by invoking the Receive
// function on the returned instance.
//
// See GetRawMempoolVerbose for the blocking version and more details.
func (c *Client) GetRawMempoolVerboseAsync() FutureGetRawMempoolVerboseResult {
	cmd := btcjson.NewGetRawMempoolCmd(btcjson.Bool(true))
	return c.SendCmd(cmd)
}

// GetRawMempoolVerbose returns a map of transaction hashes to an associated
// data structure with information about the transaction for all transactions in
// the memory pool.
//
// See GetRawMempool to retrieve only the transaction hashes instead.
func (c *Client) GetRawMempoolVerbose() (map[string]btcjson.GetRawMempoolVerboseResult, error) {
	return c.GetRawMempoolVerboseAsync().Receive()
}

// FutureEstimateFeeResult is a future promise to deliver the result of a
// EstimateFeeAsync RPC invocation (or an applicable error).
type FutureEstimateFeeResult chan *Response

// Receive waits for the Response promised by the future and returns the info
// provided by the server.
func (r FutureEstimateFeeResult) Receive() (float64, error) {
	fee, err := receiveJSON[float64](r)
	if err != nil {
		return -1, err
	}
	// Legacy backends use -1 to indicate insufficient observations.
	if fee < 0 && fee != -1 {
		return -1, fmt.Errorf("invalid estimated fee %g", fee)
	}
	return fee, nil
}

// EstimateFeeAsync returns an instance of a type that can be used to get the result
// of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See EstimateFee for the blocking version and more details.
func (c *Client) EstimateFeeAsync(numBlocks int64) FutureEstimateFeeResult {
	cmd := btcjson.NewEstimateFeeCmd(numBlocks)
	return c.SendCmd(cmd)
}

// EstimateFee returns the estimated fee per kilobyte. A legacy server
// may return -1 without an RPC error when there are too few observations.
func (c *Client) EstimateFee(numBlocks int64) (float64, error) {
	return c.EstimateFeeAsync(numBlocks).Receive()
}

// FutureEstimateSmartFeeResult is a future promise to deliver the result of a
// EstimateSmartFeeAsync RPC invocation (or an applicable error).
type FutureEstimateSmartFeeResult chan *Response

// Receive waits for the Response promised by the future and returns the
// estimated fee.
func (r FutureEstimateSmartFeeResult) Receive() (*btcjson.EstimateSmartFeeResult, error) {
	estimate, err := receiveJSON[*btcjson.EstimateSmartFeeResult](r)
	if err != nil {
		return nil, err
	}
	if estimate.FeeRate == nil && len(estimate.Errors) == 0 {
		return nil, fmt.Errorf("estimated fee response lacks both feerate and errors")
	}
	if estimate.Blocks < 0 || (estimate.FeeRate != nil && *estimate.FeeRate < 0) {
		return nil, fmt.Errorf("negative fee rate or block count")
	}
	return estimate, nil
}

// EstimateSmartFeeAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See EstimateSmartFee for the blocking version and more details.
func (c *Client) EstimateSmartFeeAsync(confTarget int64, mode *btcjson.EstimateSmartFeeMode) FutureEstimateSmartFeeResult {
	cmd := btcjson.NewEstimateSmartFeeCmd(confTarget, mode)
	return c.SendCmd(cmd)
}

// EstimateSmartFee requests the server to estimate a fee level based on the given parameters.
func (c *Client) EstimateSmartFee(confTarget int64, mode *btcjson.EstimateSmartFeeMode) (*btcjson.EstimateSmartFeeResult, error) {
	return c.EstimateSmartFeeAsync(confTarget, mode).Receive()
}

// FutureVerifyChainResult is a future promise to deliver the result of a
// VerifyChainAsync, VerifyChainLevelAsyncRPC, or VerifyChainBlocksAsync
// invocation (or an applicable error).
type FutureVerifyChainResult chan *Response

// Receive waits for the Response promised by the future and returns whether
// or not the chain verified based on the check level and number of blocks
// to verify specified in the original call.
func (r FutureVerifyChainResult) Receive() (bool, error) {
	return receiveJSON[bool](r)
}

// VerifyChainAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See VerifyChain for the blocking version and more details.
func (c *Client) VerifyChainAsync() FutureVerifyChainResult {
	cmd := btcjson.NewVerifyChainCmd(nil, nil)
	return c.SendCmd(cmd)
}

// VerifyChain requests the server to verify the block chain database using
// the default check level and number of blocks to verify.
//
// See VerifyChainLevel and VerifyChainBlocks to override the defaults.
func (c *Client) VerifyChain() (bool, error) {
	return c.VerifyChainAsync().Receive()
}

// VerifyChainLevelAsync returns an instance of a type that can be used to get
// the result of the RPC at some future time by invoking the Receive function on
// the returned instance.
//
// See VerifyChainLevel for the blocking version and more details.
func (c *Client) VerifyChainLevelAsync(checkLevel int32) FutureVerifyChainResult {
	cmd := btcjson.NewVerifyChainCmd(&checkLevel, nil)
	return c.SendCmd(cmd)
}

// VerifyChainLevel requests the server to verify the block chain database using
// the passed check level and default number of blocks to verify.
//
// The check level controls how thorough the verification is with higher numbers
// increasing the amount of checks done as consequently how long the
// verification takes.
//
// See VerifyChain to use the default check level and VerifyChainBlocks to
// override the number of blocks to verify.
func (c *Client) VerifyChainLevel(checkLevel int32) (bool, error) {
	return c.VerifyChainLevelAsync(checkLevel).Receive()
}

// VerifyChainBlocksAsync returns an instance of a type that can be used to get
// the result of the RPC at some future time by invoking the Receive function on
// the returned instance.
//
// See VerifyChainBlocks for the blocking version and more details.
func (c *Client) VerifyChainBlocksAsync(checkLevel, numBlocks int32) FutureVerifyChainResult {
	cmd := btcjson.NewVerifyChainCmd(&checkLevel, &numBlocks)
	return c.SendCmd(cmd)
}

// VerifyChainBlocks requests the server to verify the block chain database
// using the passed check level and number of blocks to verify.
//
// The check level controls how thorough the verification is with higher numbers
// increasing the amount of checks done as consequently how long the
// verification takes.
//
// The number of blocks refers to the number of blocks from the end of the
// current longest chain.
//
// See VerifyChain and VerifyChainLevel to use defaults.
func (c *Client) VerifyChainBlocks(checkLevel, numBlocks int32) (bool, error) {
	return c.VerifyChainBlocksAsync(checkLevel, numBlocks).Receive()
}

// FutureGetTxOutResult is a future promise to deliver the result of a
// GetTxOutAsync RPC invocation (or an applicable error).
type FutureGetTxOutResult chan *Response

// Receive waits for the Response promised by the future and returns a
// transaction given its hash.
func (r FutureGetTxOutResult) Receive() (*btcjson.GetTxOutResult, error) {
	data, err := ReceiveFuture(r)
	if err != nil {
		return nil, err
	}
	// A spent or unknown output is represented by a JSON null.
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return nil, nil
	}
	out, err := decodeJSON[*btcjson.GetTxOutResult](data, "confirmations", "value", "scriptPubKey", "coinbase")
	if err != nil {
		return nil, err
	}
	if _, err := decodeChainHash(out.BestBlock); err != nil {
		return nil, err
	}
	if out.Confirmations < 0 || out.Value < 0 {
		return nil, fmt.Errorf("negative output value or confirmations")
	}
	return out, nil
}

// GetTxOutAsync returns an instance of a type that can be used to get
// the result of the RPC at some future time by invoking the Receive function on
// the returned instance.
//
// See GetTxOut for the blocking version and more details.
func (c *Client) GetTxOutAsync(txHash *chainhash.Hash, index uint32, mempool bool) FutureGetTxOutResult {
	if txHash == nil {
		return newFutureError(fmt.Errorf("%w: missing transaction hash", ErrInvalidParam))
	}
	cmd := btcjson.NewGetTxOutCmd(txHash.String(), index, &mempool)
	return c.SendCmd(cmd)
}

// GetTxOut returns the transaction output info if it's unspent and
// nil, otherwise.
func (c *Client) GetTxOut(txHash *chainhash.Hash, index uint32, mempool bool) (*btcjson.GetTxOutResult, error) {
	return c.GetTxOutAsync(txHash, index, mempool).Receive()
}

// FutureGetTxOutSetInfoResult is a future promise to deliver the result of a
// GetTxOutSetInfoAsync RPC invocation (or an applicable error).
type FutureGetTxOutSetInfoResult chan *Response

// Receive waits for the Response promised by the future and returns the
// results of GetTxOutSetInfoAsync RPC invocation.
func (r FutureGetTxOutSetInfoResult) Receive() (*btcjson.GetTxOutSetInfoResult, error) {
	return receiveJSON[*btcjson.GetTxOutSetInfoResult](r)
}

// GetTxOutSetInfoAsync returns an instance of a type that can be used to get
// the result of the RPC at some future time by invoking the Receive function on
// the returned instance.
//
// See GetTxOutSetInfo for the blocking version and more details.
func (c *Client) GetTxOutSetInfoAsync() FutureGetTxOutSetInfoResult {
	cmd := btcjson.NewGetTxOutSetInfoCmd()
	return c.SendCmd(cmd)
}

// GetTxOutSetInfo returns the statistics about the unspent transaction output
// set.
func (c *Client) GetTxOutSetInfo() (*btcjson.GetTxOutSetInfoResult, error) {
	return c.GetTxOutSetInfoAsync().Receive()
}

// FutureRescanBlocksResult is a future promise to deliver the result of a
// RescanBlocksAsync RPC invocation (or an applicable error).
//
// NOTE: This is a btcsuite extension ported from
// github.com/decred/dcrrpcclient.
type FutureRescanBlocksResult chan *Response

// Receive waits for the Response promised by the future and returns the
// discovered rescanblocks data.
//
// NOTE: This is a btcsuite extension ported from
// github.com/decred/dcrrpcclient.
func (r FutureRescanBlocksResult) Receive() ([]btcjson.RescannedBlock, error) {
	reply, err := receiveResponse(r)
	if err != nil {
		return nil, err
	}
	blocks, err := decodeJSON[[]btcjson.RescannedBlock](reply.result)
	if err != nil {
		return nil, err
	}
	remaining := reply.selection
	for i, block := range blocks {
		if _, err := decodeChainHash(block.Hash); err != nil {
			return nil, fmt.Errorf("rescanblocks entry %d: %w", i, err)
		}
		// The node omits blocks without matches, so results must form
		// an ordered subsequence of the original request.
		if reply.selection != nil {
			for len(remaining) > 0 && !strings.EqualFold(remaining[0], block.Hash) {
				remaining = remaining[1:]
			}
			if len(remaining) == 0 {
				return nil, fmt.Errorf("rescanblocks entry %d is outside the remaining scan range", i)
			}
			remaining = remaining[1:]
		}
		if len(block.Transactions) == 0 {
			return nil, fmt.Errorf("rescanblocks entry %d has no transactions", i)
		}
		for j, encoded := range block.Transactions {
			raw, err := hex.DecodeString(encoded)
			if err == nil {
				_, err = rpcwire.DecodeTx(raw)
			}
			if err != nil {
				return nil, fmt.Errorf("rescanblocks entry %d transaction %d: %w", i, j, err)
			}
		}
	}
	return blocks, nil
}

// RescanBlocksAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See RescanBlocks for the blocking version and more details.
//
// NOTE: This is a btcsuite extension ported from
// github.com/decred/dcrrpcclient.
func (c *Client) RescanBlocksAsync(blockHashes []chainhash.Hash) FutureRescanBlocksResult {
	if c.config.HTTPPostMode {
		return newFutureError(ErrWebsocketsRequired)
	}
	strBlockHashes := make([]string, len(blockHashes))
	for i := range blockHashes {
		strBlockHashes[i] = blockHashes[i].String()
	}

	cmd := btcjson.NewRescanBlocksCmd(strBlockHashes)
	return c.SendCmd(cmd)
}

// RescanBlocks rescans the blocks identified by blockHashes, in order, using
// the websocket client's loaded transaction filter. The blocks must be
// adjacent and remain on the active chain throughout the scan.
//
// NOTE: This is a btcsuite extension ported from
// github.com/decred/dcrrpcclient.
func (c *Client) RescanBlocks(blockHashes []chainhash.Hash) ([]btcjson.RescannedBlock, error) {
	return c.RescanBlocksAsync(blockHashes).Receive()
}

// FutureInvalidateBlockResult is a future promise to deliver the result of a
// InvalidateBlockAsync RPC invocation (or an applicable error).
type FutureInvalidateBlockResult chan *Response

// Receive waits for the Response promised by the future and returns the raw
// block requested from the server given its hash.
func (r FutureInvalidateBlockResult) Receive() error {
	_, err := ReceiveFuture(r)

	return err
}

// InvalidateBlockAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See InvalidateBlock for the blocking version and more details.
func (c *Client) InvalidateBlockAsync(blockHash *chainhash.Hash) FutureInvalidateBlockResult {
	hash := ""
	if blockHash != nil {
		hash = blockHash.String()
	}

	cmd := btcjson.NewInvalidateBlockCmd(hash)
	return c.SendCmd(cmd)
}

// InvalidateBlock invalidates a specific block.
func (c *Client) InvalidateBlock(blockHash *chainhash.Hash) error {
	return c.InvalidateBlockAsync(blockHash).Receive()
}

// FutureGetCFilterResult is a future promise to deliver the result of a
// GetCFilterAsync RPC invocation (or an applicable error).
type FutureGetCFilterResult chan *Response

// Receive waits for the Response promised by the future and returns the raw
// filter requested from the server given its block hash.
func (r FutureGetCFilterResult) Receive() (*wire.MsgCFilter, error) {
	encoded, err := receiveJSON[string](r)
	if err != nil {
		return nil, err
	}
	data, err := decodeFilter(encoded)
	if err != nil {
		return nil, err
	}
	// Only the filter bytes are returned by this RPC.
	return &wire.MsgCFilter{Data: data}, nil
}

// GetCFilterAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See GetCFilter for the blocking version and more details.
func (c *Client) GetCFilterAsync(blockHash *chainhash.Hash,
	filterType wire.FilterType) FutureGetCFilterResult {
	if blockHash == nil {
		return newFutureError(fmt.Errorf("%w: missing block hash", ErrInvalidParam))
	}
	cmd := btcjson.NewGetCFilterCmd(blockHash.String(), filterType)
	return c.SendCmd(cmd)
}

// GetCFilter returns a raw filter from the server given its block hash.
func (c *Client) GetCFilter(blockHash *chainhash.Hash,
	filterType wire.FilterType) (*wire.MsgCFilter, error) {
	return c.GetCFilterAsync(blockHash, filterType).Receive()
}

// FutureGetCFilterHeaderResult is a future promise to deliver the result of a
// GetCFilterHeaderAsync RPC invocation (or an applicable error).
type FutureGetCFilterHeaderResult chan *Response

// Receive waits for the Response promised by the future and returns the raw
// filter header requested from the server given its block hash.
func (r FutureGetCFilterHeaderResult) Receive() (*wire.MsgCFHeaders, error) {
	header, err := receiveHash(r)
	if err != nil {
		return nil, err
	}
	return &wire.MsgCFHeaders{PrevFilterHeader: *header}, nil
}

// GetCFilterHeaderAsync returns an instance of a type that can be used to get
// the result of the RPC at some future time by invoking the Receive function
// on the returned instance.
//
// See GetCFilterHeader for the blocking version and more details.
func (c *Client) GetCFilterHeaderAsync(blockHash *chainhash.Hash,
	filterType wire.FilterType) FutureGetCFilterHeaderResult {
	if blockHash == nil {
		return newFutureError(fmt.Errorf("%w: missing block hash", ErrInvalidParam))
	}
	cmd := btcjson.NewGetCFilterHeaderCmd(blockHash.String(), filterType)
	return c.SendCmd(cmd)
}

// GetCFilterHeader returns a raw filter header from the server given its block
// hash.
func (c *Client) GetCFilterHeader(blockHash *chainhash.Hash,
	filterType wire.FilterType) (*wire.MsgCFHeaders, error) {
	return c.GetCFilterHeaderAsync(blockHash, filterType).Receive()
}

// FutureGetBlockStatsResult is a future promise to deliver the result of a
// GetBlockStatsAsync RPC invocation (or an applicable error).
type FutureGetBlockStatsResult chan *Response

// Receive waits for the Response promised by the future and returns statistics
// of a block at a certain height.
func (r FutureGetBlockStatsResult) Receive() (*btcjson.GetBlockStatsResult, error) {
	reply, err := receiveResponse(r)
	if err != nil {
		return nil, err
	}
	// A selection can omit the block hash. Missing requested fields,
	// however, must not look like legitimate zero statistics.
	result, err := decodeJSON[*btcjson.GetBlockStatsResult](reply.result, reply.selection...)
	if err != nil {
		return nil, err
	}
	if result.Height < 0 {
		return nil, fmt.Errorf("invalid block statistics height %d", result.Height)
	}
	if h := reply.requestedHeight; h != nil && slices.Contains(reply.selection, "height") && result.Height != *h {
		return nil, fmt.Errorf("received statistics for height %d, requested %d", result.Height, *h)
	}
	if result.Hash != "" || slices.Contains(reply.selection, "blockhash") {
		if err := checkBlockResultHash(result.Hash, reply.requestedHash); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// GetBlockStatsAsync returns an instance of a type that can be used to get
// the result of the RPC at some future time by invoking the Receive function on
// the returned instance.
//
// See GetBlockStats for the blocking version and more details.
func (c *Client) GetBlockStatsAsync(hashOrHeight interface{}, stats *[]string) FutureGetBlockStatsResult {
	switch hash := hashOrHeight.(type) {
	case nil:
		return newFutureError(fmt.Errorf("%w: missing block hash or height", ErrInvalidParam))
	case *chainhash.Hash:
		if hash == nil {
			return newFutureError(fmt.Errorf("%w: missing block hash", ErrInvalidParam))
		}
		hashOrHeight = hash.String()
	case chainhash.Hash:
		hashOrHeight = hash.String()
	}

	cmd := btcjson.NewGetBlockStatsCmd(btcjson.HashOrHeight{Value: hashOrHeight}, stats)
	return c.SendCmd(cmd)
}

// GetBlockStats returns block statistics. First argument specifies height or hash of the target block.
// Second argument allows to select certain stats to return.
func (c *Client) GetBlockStats(hashOrHeight interface{}, stats *[]string) (*btcjson.GetBlockStatsResult, error) {
	return c.GetBlockStatsAsync(hashOrHeight, stats).Receive()
}

// FutureDeriveAddressesResult is a future promise to deliver the result of an
// DeriveAddressesAsync RPC invocation (or an applicable error).
type FutureDeriveAddressesResult chan *Response

// Receive waits for the Response promised by the future and derives one or more addresses
// corresponding to the given output descriptor.
func (r FutureDeriveAddressesResult) Receive() (*btcjson.DeriveAddressesResult, error) {
	addresses, err := receiveJSON[btcjson.DeriveAddressesResult](r)
	if err != nil {
		return nil, err
	}
	for i, addr := range addresses {
		if addr == "" {
			return nil, fmt.Errorf("deriveaddresses returned an empty address at index %d", i)
		}
	}
	return &addresses, nil
}

// DeriveAddressesAsync returns an instance of a type that can be used to get the result
// of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See DeriveAddresses for the blocking version and more details.
func (c *Client) DeriveAddressesAsync(descriptor string, descriptorRange *btcjson.DescriptorRange) FutureDeriveAddressesResult {
	cmd := btcjson.NewDeriveAddressesCmd(descriptor, descriptorRange)
	return c.SendCmd(cmd)
}

// DeriveAddresses derives one or more addresses corresponding to an output
// descriptor. If a ranged descriptor is used, the end or the range
// (in [begin,end] notation) to derive must be specified.
func (c *Client) DeriveAddresses(descriptor string, descriptorRange *btcjson.DescriptorRange) (*btcjson.DeriveAddressesResult, error) {
	return c.DeriveAddressesAsync(descriptor, descriptorRange).Receive()
}

// FutureGetDescriptorInfoResult is a future promise to deliver the result of a
// GetDescriptorInfoAsync RPC invocation (or an applicable error).
type FutureGetDescriptorInfoResult chan *Response

// Receive waits for the Response promised by the future and returns the analysed
// info of the descriptor.
func (r FutureGetDescriptorInfoResult) Receive() (*btcjson.GetDescriptorInfoResult, error) {
	info, err := receiveJSON[*btcjson.GetDescriptorInfoResult](r, "isrange", "issolvable", "hasprivatekeys")
	if err != nil {
		return nil, err
	}
	if info.Descriptor == "" {
		return nil, fmt.Errorf("getdescriptorinfo returned an empty descriptor")
	}
	return info, nil
}

// GetDescriptorInfoAsync returns an instance of a type that can be used to get
// the result of the RPC at some future time by invoking the Receive function on
// the returned instance.
//
// See GetDescriptorInfo for the blocking version and more details.
func (c *Client) GetDescriptorInfoAsync(descriptor string) FutureGetDescriptorInfoResult {
	cmd := btcjson.NewGetDescriptorInfoCmd(descriptor)
	return c.SendCmd(cmd)
}

// GetDescriptorInfo returns the analysed info of a descriptor string, by invoking the
// getdescriptorinfo RPC.
//
// Use this function to analyse a descriptor string, or compute the checksum
// for a descriptor without one.
//
// See btcjson.GetDescriptorInfoResult for details about the result.
func (c *Client) GetDescriptorInfo(descriptor string) (*btcjson.GetDescriptorInfoResult, error) {
	return c.GetDescriptorInfoAsync(descriptor).Receive()
}

// FutureReconsiderBlockResult is a future promise to deliver the result of a
// ReconsiderBlockAsync RPC invocation (or an applicable error).
type FutureReconsiderBlockResult chan *Response

// Receive waits for the Response promised by the future and returns the raw
// block requested from the server given its hash.
func (r FutureReconsiderBlockResult) Receive() error {
	_, err := ReceiveFuture(r)
	return err
}

// ReconsiderBlockAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on the
// returned instance.
//
// See ReconsiderBlock for the blocking version and more details.
func (c *Client) ReconsiderBlockAsync(
	blockHash *chainhash.Hash) FutureReconsiderBlockResult {

	hash := ""
	if blockHash != nil {
		hash = blockHash.String()
	}

	cmd := btcjson.NewReconsiderBlockCmd(hash)
	return c.SendCmd(cmd)
}

// ReconsiderBlock reconsiders an verifies a specific block and the branch that
// the block is included in.  If the block is valid on reconsideration, the chain
// will reorg to that block if it has more PoW than the current tip.
func (c *Client) ReconsiderBlock(blockHash *chainhash.Hash) error {
	return c.ReconsiderBlockAsync(blockHash).Receive()
}
