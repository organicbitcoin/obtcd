// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bufio"
	"bytes"
	"container/heap"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/btcsuite/btcd/scripts/validationfile"
	"github.com/btcsuite/btcd/scripts/validationrpc"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

type config struct {
	RPCHost            string
	RPCUser            string
	RPCPass            string
	RPCCert            string
	Network            *chaincfg.Params
	StartHeight        int32
	EndHeight          int32
	EndSet             bool
	Verbose            bool
	log                validationfile.Printer
	JSON               bool
	OutputFile         string
	MaxIssues          int
	CheckReapSelection bool
	BlockCacheDir      string
	Offline            bool
	cachedHashes       map[int32]*chainhash.Hash
	CheckpointFile     string
	CheckpointEvery    int32
	Resume             bool
	ProgressEvery      int32
	RPCRetries         int
}

type trackedUTXO struct {
	OutPoint    wire.OutPoint
	Value       int64
	PkScript    []byte
	BlockHeight int32
	IsCoinbase  bool
}

type auditIssue struct {
	Category  string `json:"category"`
	Height    int32  `json:"height"`
	BlockHash string `json:"block_hash"`
	TxID      string `json:"txid,omitempty"`
	Kind      string `json:"kind"`
	Detail    string `json:"detail"`
}

type heavyReapBlock struct {
	Height int32  `json:"height"`
	Inputs int    `json:"inputs"`
	TxID   string `json:"txid"`
}

type auditSummary struct {
	Network             string           `json:"network"`
	StartHeight         int32            `json:"start_height"`
	EndHeight           int32            `json:"end_height"`
	TipHeight           int32            `json:"tip_height"`
	AuditedBlocks       int64            `json:"audited_blocks"`
	ReapBlocks          int64            `json:"reap_blocks"`
	MaxReapInputs       int              `json:"max_reap_inputs"`
	MaxBlockTxs         int              `json:"max_block_txs"`
	IssueCount          int64            `json:"issue_count"`
	ConsensusIssueCount int64            `json:"consensus_issue_count"`
	AuditIssueCount     int64            `json:"audit_issue_count"`
	HeavyReapBlocks     []heavyReapBlock `json:"heavy_reap_blocks,omitempty"`
}

type auditReport struct {
	Summary     auditSummary `json:"summary"`
	FirstIssues []auditIssue `json:"first_issues,omitempty"`
}

type auditCheckpoint struct {
	Version            int              `json:"version"`
	Network            string           `json:"network"`
	StartHeight        int32            `json:"start_height"`
	EndHeight          int32            `json:"end_height"`
	TipHeight          int32            `json:"tip_height"`
	CheckReapSelection *bool            `json:"check_reap_selection"`
	CompletedHeight    int32            `json:"completed_height"`
	PrevHash           string           `json:"prev_hash,omitempty"`
	Accumulator        string           `json:"accumulator"`
	Report             auditReport      `json:"report"`
	LiveUTXOs          []checkpointUTXO `json:"live_utxos"`
	LiveCRC            *uint32          `json:"live_utxos_crc32c,omitempty"`
}

// A zero output index, zero value, empty script and false coinbase flag
// are valid. Keep them distinct from missing or null fields on restore.
type checkpointUTXO struct {
	Hash        string  `json:"hash"`
	Index       *uint32 `json:"index"`
	Value       *int64  `json:"value"`
	PkScript    *string `json:"pk_script"`
	BlockHeight int32   `json:"block_height"`
	IsCoinbase  *bool   `json:"is_coinbase"`
}

type replayAuditor struct {
	cfg          *config
	net          *chaincfg.Params
	expiryParams *chaincfg.ExpiryParams
	reapParams   reap.REAPParams
	liveUTXOs    map[wire.OutPoint]*trackedUTXO
	accumulator  *expiryindex.MuHash
	report       auditReport
	prevHash     *chainhash.Hash
}

func main() {
	os.Exit(runCommand(os.Args[1:], os.Stdout, os.Stderr))
}

func runCommand(args []string, stdout, stderr io.Writer) int {
	cfg, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		diagnostic := validationfile.Printer{Out: stderr}
		diagnostic.Printf("replay_block_audit: configuration error: %v\n", err)
		return 1
	}
	report, err := executeAudit(cfg)
	if err == nil {
		err = outputReport(cfg, report, stdout)
	}
	if err != nil {
		cfg.log.Printf("replay_block_audit: %v\n", err)
		return 1
	}
	if report.Summary.IssueCount > 0 || cfg.log.Err() != nil {
		return 1
	}
	return 0
}

func executeAudit(cfg *config) (*auditReport, error) {
	var client *rpcclient.Client
	var err error
	if !cfg.Offline {
		client, err = createRPCClient(cfg)
		if err != nil {
			return nil, fmt.Errorf("create RPC client: %w", err)
		}
		defer func() {
			client.Shutdown()
			client.WaitForShutdown()
		}()
	}

	tipHeight, err := resolveTipHeight(client, cfg, cfg.Network)
	if err != nil {
		return nil, fmt.Errorf("resolve tip height: %w", err)
	}
	if !cfg.EndSet {
		cfg.EndHeight = tipHeight
	}
	if cfg.EndHeight > tipHeight {
		return nil, fmt.Errorf("requested end height %d exceeds tip %d", cfg.EndHeight, tipHeight)
	}
	if cfg.StartHeight < 0 || cfg.StartHeight > cfg.EndHeight {
		return nil, fmt.Errorf("invalid height range start=%d end=%d", cfg.StartHeight, cfg.EndHeight)
	}
	report, err := runAudit(client, cfg, cfg.Network, tipHeight)
	if err != nil {
		return nil, fmt.Errorf("run audit: %w", err)
	}
	return report, nil
}

func parseFlags(args []string, usage io.Writer) (*config, error) {
	cfg := &config{}
	cfg.log.Out = usage
	var network string
	var startHeight, endHeight, checkpointEvery, progressEvery int64
	fs := flag.NewFlagSet("replay_block_audit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	fs.StringVar(&cfg.RPCHost, "rpchost", "", "RPC server host:port (auto-detected if empty)")
	fs.StringVar(&cfg.RPCUser, "rpcuser", "", "RPC username")
	fs.StringVar(&cfg.RPCPass, "rpcpass", "", "RPC password")
	fs.StringVar(&cfg.RPCCert, "rpccert", "", "RPC TLS certificate path")
	fs.StringVar(&network, "network", "obtcregtest", "network: obtcregtest|obtctestnet|obtcmainnet|obtcmainnet72h|regtest|testnet|mainnet")
	fs.Int64Var(&startHeight, "start", 0, "first block height to count in the audit report")
	fs.Int64Var(&endHeight, "end", -1, "last block height to audit (defaults to tip)")
	fs.BoolVar(&cfg.Verbose, "verbose", false, "print progress to stderr")
	fs.BoolVar(&cfg.JSON, "json", false, "print JSON report to stdout")
	fs.StringVar(&cfg.OutputFile, "output", "", "write JSON report to file")
	fs.IntVar(&cfg.MaxIssues, "max-issues", 20, "maximum issues to keep in the report body")
	fs.BoolVar(&cfg.CheckReapSelection, "check-reap-selection", false, "also enforce the current deterministic REAP selection policy")
	fs.StringVar(&cfg.BlockCacheDir, "block-cache-dir", "", "directory for raw block cache; enables resumable fetch and offline replays")
	fs.BoolVar(&cfg.Offline, "offline", false, "read blocks only from -block-cache-dir without RPC")
	fs.StringVar(&cfg.CheckpointFile, "checkpoint", "", "checkpoint file for resumable full-chain audits")
	fs.Int64Var(&checkpointEvery, "checkpoint-every", 100, "write checkpoint every N blocks when -checkpoint is set")
	fs.BoolVar(&cfg.Resume, "resume", false, "resume from -checkpoint if it exists")
	fs.Int64Var(&progressEvery, "progress-every", 100, "verbose progress interval in blocks")
	fs.IntVar(&cfg.RPCRetries, "rpc-retries", 5, "number of retries for transient RPC read failures")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(usage)
			if _, err := fmt.Fprintln(usage, "Usage of replay_block_audit:"); err != nil {
				return nil, err
			}
			fs.PrintDefaults()
		}
		return nil, err
	}
	if fs.NArg() != 0 {
		return nil, errors.New("unexpected positional arguments")
	}
	if cfg.Resume && cfg.CheckpointFile == "" {
		return nil, errors.New("-resume requires -checkpoint")
	}
	if startHeight < 0 || startHeight > math.MaxInt32 || endHeight < -1 || endHeight > math.MaxInt32 {
		return nil, fmt.Errorf("block heights must be in [0,%d] or -end=-1 for the tip", math.MaxInt32)
	}
	if endHeight >= 0 && startHeight > endHeight {
		return nil, errors.New("start height exceeds end height")
	}

	if cfg.Offline && cfg.BlockCacheDir == "" {
		return nil, errors.New("offline mode requires -block-cache-dir")
	}
	if !cfg.Offline && (cfg.RPCUser == "" || cfg.RPCPass == "") {
		return nil, errors.New("rpcuser and rpcpass are required")
	}
	if cfg.MaxIssues < 0 {
		return nil, fmt.Errorf("max-issues must be >= 0")
	}
	if checkpointEvery < 0 || checkpointEvery > math.MaxInt32 {
		return nil, fmt.Errorf("checkpoint-every must be in [0,%d]", math.MaxInt32)
	}
	if progressEvery < 0 || progressEvery > math.MaxInt32 {
		return nil, fmt.Errorf("progress-every must be in [0,%d]", math.MaxInt32)
	}
	// Include the first attempt when bounding the loop on 32-bit hosts.
	if cfg.RPCRetries < 0 || cfg.RPCRetries >= math.MaxInt32 {
		return nil, fmt.Errorf("rpc-retries must be in [0,%d]", math.MaxInt32-1)
	}
	cfg.CheckpointEvery = int32(checkpointEvery)
	cfg.ProgressEvery = int32(progressEvery)
	if endHeight >= 0 {
		cfg.EndHeight = int32(endHeight)
		cfg.EndSet = true
	}
	cfg.StartHeight = int32(startHeight)
	net, port, err := resolveNetwork(network)
	if err != nil {
		return nil, err
	}
	cfg.Network = net
	if cfg.RPCHost == "" {
		cfg.RPCHost = "127.0.0.1:" + port
	}
	if err := validatePaths(cfg); err != nil {
		return nil, fmt.Errorf("validation paths: %w", err)
	}
	return cfg, nil
}

func validatePaths(cfg *config) error {
	if err := validationfile.CheckDistinct(cfg.RPCCert, cfg.OutputFile, cfg.CheckpointFile, cfg.BlockCacheDir); err != nil {
		return err
	}
	if cfg.BlockCacheDir == "" {
		return nil
	}
	dir, err := validationfile.Resolve(cacheNetworkDir(cfg, cfg.Network))
	if err != nil {
		return err
	}
	// A checkpoint beside the per-network cache directory is supported.
	// Within it, .block names belong to the cache, even on first fetch.
	for _, path := range []string{cfg.OutputFile, cfg.CheckpointFile} {
		if path == "" {
			continue
		}
		resolved, err := validationfile.Resolve(path)
		if err != nil {
			return err
		}
		if strings.EqualFold(dir, resolved) ||
			(strings.EqualFold(dir, filepath.Dir(resolved)) && strings.EqualFold(filepath.Ext(resolved), ".block")) {
			return fmt.Errorf("%q conflicts with the block cache", path)
		}
	}
	return nil
}

// Resolve the chain and the matching RPC port together. An alias must
// never silently route a request to a different network.
func resolveNetwork(name string) (*chaincfg.Params, string, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "obtcregtest", "obtc-regtest":
		return &chaincfg.ObtcRegTestParams, "29528", nil
	case "obtctestnet", "obtc-testnet":
		return &chaincfg.ObtcTestNetParams, "19528", nil
	case "obtcmainnet", "obtc-mainnet":
		return &chaincfg.ObtcMainNetParams, "9528", nil
	case "obtcmainnet72h", "obtc-mainnet-72h":
		return &chaincfg.ObtcMainNet72hParams, "39528", nil
	case "regtest":
		return &chaincfg.RegressionNetParams, "18334", nil
	case "testnet", "testnet3":
		return &chaincfg.TestNet3Params, "18334", nil
	case "mainnet":
		return &chaincfg.MainNetParams, "8334", nil
	default:
		return nil, "", fmt.Errorf("unsupported network %q", name)
	}
}

func resolveTipHeight(client *rpcclient.Client, cfg *config, net *chaincfg.Params) (int32, error) {
	if cfg.Offline {
		return indexOfflineCache(cfg, net)
	}
	tipHeight, err := retryRPC(cfg, "getblockcount", func() (int32, error) {
		return validationrpc.Height(client)
	})
	if err != nil {
		return 0, fmt.Errorf("get block count: %w", err)
	}
	name, err := retryRPC(cfg, "getblockchaininfo", func() (string, error) {
		return validationrpc.Chain(client)
	})
	if err != nil {
		return 0, err
	}
	if name != net.Name {
		return 0, fmt.Errorf("RPC chain %q does not match expected %q", name, net.Name)
	}
	return tipHeight, nil
}

func getBlockAtHeight(client *rpcclient.Client, cfg *config, net *chaincfg.Params, height int32) (*wire.MsgBlock, *chainhash.Hash, error) {
	if cfg.Offline {
		return readCachedBlockAtHeight(cfg, net, height)
	}

	blockHash, err := getBlockHashWithRetry(client, cfg, height)
	if err != nil {
		return nil, nil, fmt.Errorf("get block hash at %d: %w", height, err)
	}
	if height == 0 && *blockHash != *net.GenesisHash {
		return nil, nil, fmt.Errorf("unexpected genesis hash %s for %s", blockHash, net.Name)
	}
	var cacheErr error
	if cfg.BlockCacheDir != "" {
		block, err := readCachedBlock(cfg, net, height, blockHash)
		if err == nil {
			return block, blockHash, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			cacheErr = fmt.Errorf("read cached block %d: %w", height, err)
			if cfg.Verbose {
				cfg.log.Printf("[audit] ignoring invalid cache entry at height %d: %v\n", height, err)
			}
		}
	}

	block, err := retryRPC(cfg, fmt.Sprintf("getblock hash=%s", blockHash), func() (*wire.MsgBlock, error) {
		return client.GetBlock(blockHash)
	})
	if err != nil {
		return nil, nil, errors.Join(cacheErr, fmt.Errorf("get block %s: %w", blockHash, err))
	}
	if err := checkTransactionList(block, height); err != nil {
		return nil, nil, errors.Join(cacheErr, err)
	}
	if cfg.BlockCacheDir != "" {
		if err := writeCachedBlock(cfg, net, height, blockHash, block); err != nil {
			return nil, nil, errors.Join(cacheErr, err)
		}
	}
	return block, blockHash, nil
}

func getBlockHashWithRetry(client *rpcclient.Client, cfg *config, height int32) (*chainhash.Hash, error) {
	return retryRPC(cfg, fmt.Sprintf("getblockhash height=%d", height), func() (*chainhash.Hash, error) {
		return client.GetBlockHash(int64(height))
	})
}

// RPCRetries is the number of additional reads. Don't wait after the last
// failure, or repeat earlier successful calls when just one read fails.
func retryRPC[T any](cfg *config, operation string, read func() (T, error)) (T, error) {
	for attempt := 0; ; attempt++ {
		result, err := read()
		if err == nil || attempt >= cfg.RPCRetries {
			return result, err
		}
		delay := time.Duration(min(attempt+1, 5)) * time.Second
		if cfg.Verbose {
			cfg.log.Printf("[audit] rpc retry operation=%q attempt=%d/%d delay=%s err=%v\n",
				operation, attempt+2, cfg.RPCRetries+1, delay, err)
		}
		time.Sleep(delay)
	}
}

func cacheNetworkDir(cfg *config, net *chaincfg.Params) string {
	return filepath.Join(cfg.BlockCacheDir, net.Name)
}

func cachedBlockPath(cfg *config, net *chaincfg.Params, height int32, hash *chainhash.Hash) string {
	return filepath.Join(cacheNetworkDir(cfg, net), fmt.Sprintf("%09d-%s.block", height, hash))
}

// indexOfflineCache takes one snapshot of the directory, instead of
// globbing the full cache again for each replayed height. A nil hash
// marks an ambiguous height. Forks beyond the requested end do not
// prevent auditing an earlier, unambiguous prefix.
func indexOfflineCache(cfg *config, net *chaincfg.Params) (int32, error) {
	cfg.cachedHashes = nil
	dir, err := os.Open(cacheNetworkDir(cfg, net))
	if err != nil {
		return 0, err
	}
	index := make(map[int32]*chainhash.Hash)
	tip, readErr := readCacheDir(dir, net, index)
	if err := errors.Join(readErr, dir.Close()); err != nil {
		return 0, err
	}
	cfg.cachedHashes = index
	return tip, nil
}

func readCacheDir(dir *os.File, net *chaincfg.Params, index map[int32]*chainhash.Hash) (int32, error) {
	tip := int32(-1)
	for {
		entries, err := dir.ReadDir(512)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasSuffix(name, ".block") {
				continue
			}
			height, hash, parseErr := parseCacheName(name)
			if parseErr != nil || !entry.Type().IsRegular() {
				return 0, fmt.Errorf("invalid block cache entry %q", name)
			}
			if height == 0 && *hash != *net.GenesisHash {
				return 0, fmt.Errorf("unexpected cached genesis hash %s for %s", hash, net.Name)
			}
			if _, ok := index[height]; ok {
				hash = nil
			}
			index[height] = hash
			tip = max(tip, height)
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	if tip < 0 {
		return 0, fmt.Errorf("no cached blocks found under %s", dir.Name())
	}
	return tip, nil
}

func parseCacheName(name string) (int32, *chainhash.Hash, error) {
	// Nine digits are a minimum width, not an upper bound.
	prefix, id, _ := strings.Cut(strings.TrimSuffix(name, ".block"), "-")
	h, err := strconv.ParseUint(prefix, 10, 31)
	if err != nil {
		return 0, nil, err
	}
	hash, err := chainhash.NewHashFromStr(id)
	if err != nil || fmt.Sprintf("%09d-%s.block", h, hash) != name {
		return 0, nil, errors.New("noncanonical block cache filename")
	}
	return int32(h), hash, nil
}

func readCachedBlockAtHeight(cfg *config, net *chaincfg.Params, height int32) (*wire.MsgBlock, *chainhash.Hash, error) {
	hash, ok := cfg.cachedHashes[height]
	if !ok {
		return nil, nil, fmt.Errorf("cached block missing at height %d", height)
	}
	if hash == nil {
		return nil, nil, fmt.Errorf("multiple cached blocks at height %d", height)
	}
	block, err := readCachedBlock(cfg, net, height, hash)
	if err != nil {
		return nil, nil, err
	}
	return block, hash, nil
}

func readCachedBlock(cfg *config, net *chaincfg.Params, height int32, hash *chainhash.Hash) (*wire.MsgBlock, error) {
	path := cachedBlockPath(cfg, net, height, hash)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > wire.MaxBlockPayload {
		return nil, fmt.Errorf("invalid cache entry %q at height %d", path, height)
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if int64(len(payload)) != info.Size() {
		return nil, fmt.Errorf("cached block %d changed during read", height)
	}
	reader := bytes.NewReader(payload)
	var block wire.MsgBlock
	if err := block.Deserialize(reader); err != nil {
		return nil, fmt.Errorf("deserialize cached block %s: %w", path, err)
	}
	if reader.Len() != 0 {
		return nil, fmt.Errorf("cached block %d has %d trailing bytes", height, reader.Len())
	}
	if got := block.BlockHash(); got != *hash {
		return nil, fmt.Errorf("cached block %d has hash %s, expected %s", height, got, hash)
	}
	if err := checkTransactionList(&block, height); err != nil {
		return nil, err
	}
	return &block, nil
}

// The block hash covers the header. Check the transaction list as well
// before trusting a cached body or populating the cache from an RPC.
func checkTransactionList(block *wire.MsgBlock, height int32) error {
	var root chainhash.Hash
	txs := btcutil.NewBlock(block).Transactions()
	if len(txs) > 0 {
		root = blockchain.CalcMerkleRoot(txs, false)
	}
	if root != block.Header.MerkleRoot {
		return fmt.Errorf("transaction list does not match the header at height %d", height)
	}
	// Check basic transaction structure before applying outputs. A bad
	// amount or a repeated transaction can leave an unusable checkpoint.
	seen := make(map[chainhash.Hash]struct{}, len(txs))
	for i, tx := range txs {
		if err := blockchain.CheckTransactionSanity(tx); err != nil {
			return fmt.Errorf("transaction %d at height %d: %w", i, height, err)
		}
		hash := *tx.Hash()
		if _, ok := seen[hash]; ok {
			return fmt.Errorf("duplicate transaction %s at height %d", hash, height)
		}
		seen[hash] = struct{}{}
	}
	return nil
}

func writeCachedBlock(cfg *config, net *chaincfg.Params, height int32, hash *chainhash.Hash, block *wire.MsgBlock) error {
	if block.BlockHash() != *hash {
		return fmt.Errorf("block does not match cache key at height %d", height)
	}
	dir := cacheNetworkDir(cfg, net)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create block cache dir: %w", err)
	}
	path := cachedBlockPath(cfg, net, height, hash)
	err := validationfile.WriteCache(path, func(w io.Writer) error {
		out := bufio.NewWriter(w)
		if err := block.Serialize(out); err != nil {
			return err
		}
		return out.Flush()
	})
	if err != nil {
		return fmt.Errorf("write cached block %d: %w", height, err)
	}
	return nil
}

func createRPCClient(cfg *config) (*rpcclient.Client, error) {
	return validationrpc.NewClient(cfg.RPCHost, cfg.RPCUser, cfg.RPCPass, cfg.RPCCert)
}

// A checkpoint may describe a block that was disconnected between runs.
// Check the completed height even if no blocks remain to be replayed.
func verifyAnchor(client *rpcclient.Client, cfg *config, net *chaincfg.Params, height int32, want *chainhash.Hash) error {
	var hash *chainhash.Hash
	var err error
	if cfg.Offline {
		_, hash, err = readCachedBlockAtHeight(cfg, net, height)
	} else {
		hash, err = getBlockHashWithRetry(client, cfg, height)
	}
	if err != nil {
		return fmt.Errorf("read anchor at %d: %w", height, err)
	}
	if *hash != *want {
		return fmt.Errorf("block at height %d changed from %s to %s", height, want, hash)
	}
	return nil
}

func runAudit(client *rpcclient.Client, cfg *config, net *chaincfg.Params, tipHeight int32) (*auditReport, error) {
	auditor := &replayAuditor{
		cfg:          cfg,
		net:          net,
		expiryParams: chaincfg.GetExpiryParams(net),
		reapParams:   reap.DefaultREAPParamsForNet(net, reap.SortModeStrict),
		liveUTXOs:    make(map[wire.OutPoint]*trackedUTXO),
		accumulator:  expiryindex.NewMuHash(),
		report: auditReport{
			Summary: auditSummary{
				Network:     net.Name,
				StartHeight: cfg.StartHeight,
				EndHeight:   cfg.EndHeight,
				TipHeight:   tipHeight,
			},
		},
	}

	// The exclusive successor of the last valid height needs 33 bits.
	var nextHeight int64
	if cfg.Resume && cfg.CheckpointFile != "" {
		resumed, completedHeight, err := loadCheckpoint(cfg, net, tipHeight)
		if err != nil {
			return nil, err
		}
		if resumed != nil {
			if err := verifyAnchor(client, cfg, net, completedHeight, resumed.prevHash); err != nil {
				return nil, fmt.Errorf("verify checkpoint: %w", err)
			}
			auditor = resumed
			nextHeight = int64(completedHeight) + 1
			if cfg.Verbose {
				cfg.log.Printf("[audit] resumed checkpoint height=%d next=%d utxos=%d issues=%d\n",
					completedHeight, nextHeight, len(auditor.liveUTXOs), auditor.report.Summary.IssueCount)
			}
		}
	}

	startedAt := time.Now()
	for next := nextHeight; next <= int64(cfg.EndHeight); next++ {
		height := int32(next)
		if shouldPrintProgress(cfg, height) {
			printProgress(auditor, height, startedAt)
		}

		block, hash, err := getBlockAtHeight(client, cfg, net, height)
		if err != nil {
			return nil, err
		}
		// Never combine UTXO state from disconnected branches. A changed
		// input is a replay failure and must not advance a checkpoint.
		if auditor.prevHash != nil && block.Header.PrevBlock != *auditor.prevHash {
			return nil, fmt.Errorf("prev_hash_mismatch at height %d: got %s, expected %s",
				height, block.Header.PrevBlock, auditor.prevHash)
		}
		if err := auditor.auditBlock(block, height, height >= cfg.StartHeight); err != nil {
			return nil, err
		}
		// Pre-range blocks establish the starting state. Never publish
		// a report or advance a checkpoint across an invalid prefix.
		if height < cfg.StartHeight && auditor.report.Summary.IssueCount != 0 {
			return nil, fmt.Errorf("cannot build state at height %d before -start=%d, replay with -start=0 for details",
				height, cfg.StartHeight)
		}
		save := shouldWriteCheckpoint(cfg, height)
		if !cfg.Offline && (save || height == cfg.EndHeight) {
			if err := verifyAnchor(client, cfg, net, height, hash); err != nil {
				return nil, fmt.Errorf("verify replay branch: %w", err)
			}
		}
		if save {
			if err := saveCheckpoint(cfg, auditor, height, tipHeight); err != nil {
				return nil, err
			}
		}
	}
	return &auditor.report, nil
}

func shouldPrintProgress(cfg *config, height int32) bool {
	if !cfg.Verbose {
		return false
	}
	if height == 0 || height == cfg.EndHeight {
		return true
	}
	return cfg.ProgressEvery > 0 && height%cfg.ProgressEvery == 0
}

func printProgress(a *replayAuditor, height int32, startedAt time.Time) {
	a.cfg.log.Printf("[audit] replaying block %d/%d elapsed=%s utxos=%d issues=%d reap_blocks=%d\n",
		height, a.cfg.EndHeight, time.Since(startedAt).Round(time.Second),
		len(a.liveUTXOs), a.report.Summary.IssueCount, a.report.Summary.ReapBlocks)
}

func shouldWriteCheckpoint(cfg *config, height int32) bool {
	// A zero interval disables intermediate saves only.
	return cfg.CheckpointFile != "" && (height == cfg.EndHeight ||
		(cfg.CheckpointEvery > 0 && height%cfg.CheckpointEvery == 0))
}

// Version 1 originally carried no checksum for amounts, scripts or
// coinbase flags. New files add CRC32C over the sorted, compact JSON
// rows (one newline per row), without allocating a second full payload.
// This detects accidental damage. It does not authenticate the file.
func liveChecksum(rows []checkpointUTXO) (uint32, error) {
	h := crc32.New(crc32.MakeTable(crc32.Castagnoli))
	enc := json.NewEncoder(h)
	for i := range rows {
		if err := enc.Encode(&rows[i]); err != nil {
			return 0, err
		}
	}
	return h.Sum32(), nil
}

func saveCheckpoint(cfg *config, a *replayAuditor, completedHeight, tipHeight int32) error {
	accumulator := a.accumulator.Serialize()
	prevHash := ""
	if a.prevHash != nil {
		prevHash = a.prevHash.String()
	}
	cp := auditCheckpoint{
		Version:            1,
		Network:            a.net.Name,
		StartHeight:        cfg.StartHeight,
		EndHeight:          cfg.EndHeight,
		TipHeight:          tipHeight,
		CheckReapSelection: &cfg.CheckReapSelection,
		CompletedHeight:    completedHeight,
		PrevHash:           prevHash,
		Accumulator:        hex.EncodeToString(accumulator),
		Report:             a.report,
		LiveUTXOs:          checkpointUTXOs(a.liveUTXOs),
	}
	checksum, err := liveChecksum(cp.LiveUTXOs)
	if err != nil {
		return fmt.Errorf("checksum checkpoint: %w", err)
	}
	cp.LiveCRC = &checksum
	path := filepath.Clean(cfg.CheckpointFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create checkpoint dir: %w", err)
	}
	if err := validationfile.WriteJSON(path, cp); err != nil {
		return fmt.Errorf("write checkpoint: %w", err)
	}
	if cfg.Verbose {
		cfg.log.Printf("[audit] checkpoint height=%d path=%s utxos=%d\n",
			completedHeight, path, len(cp.LiveUTXOs))
	}
	return nil
}

func parseFullHash(s string) (*chainhash.Hash, error) {
	hash, err := chainhash.NewHashFromStr(s)
	if err != nil || hash.String() != s {
		return nil, errors.New("expected a full lowercase hash")
	}
	return hash, nil
}

func (cp *auditCheckpoint) validateHeader(cfg *config, net *chaincfg.Params) (*chainhash.Hash, error) {
	if cp.Version != 1 {
		return nil, fmt.Errorf("unsupported checkpoint version %d", cp.Version)
	}
	if cp.Network != net.Name || cp.Report.Summary.Network != net.Name {
		return nil, fmt.Errorf("checkpoint or report network does not match %q", net.Name)
	}
	if cp.StartHeight != cfg.StartHeight {
		return nil, fmt.Errorf("checkpoint start height %d does not match %d", cp.StartHeight, cfg.StartHeight)
	}
	if cp.CheckReapSelection == nil || *cp.CheckReapSelection != cfg.CheckReapSelection {
		return nil, errors.New("checkpoint check-reap-selection is missing or differs from the request")
	}
	// Intermediate checkpoints can precede the requested report range
	// while the earlier UTXO state is being reconstructed.
	if cp.StartHeight < 0 || cp.StartHeight > cp.EndHeight || cp.EndHeight > cp.TipHeight ||
		cp.CompletedHeight < 0 || cp.CompletedHeight > cp.EndHeight || cp.CompletedHeight > cfg.EndHeight {
		return nil, fmt.Errorf("invalid checkpoint range %d..%d, completed=%d, tip=%d, requested end=%d",
			cp.StartHeight, cp.EndHeight, cp.CompletedHeight, cp.TipHeight, cfg.EndHeight)
	}
	if cp.LiveUTXOs == nil {
		return nil, errors.New("checkpoint missing live UTXOs")
	}
	hash, err := parseFullHash(cp.PrevHash)
	if err != nil {
		return nil, fmt.Errorf("decode checkpoint previous hash: %w", err)
	}
	if cp.CompletedHeight == 0 && *hash != *net.GenesisHash {
		return nil, errors.New("checkpoint genesis hash differs from selected network")
	}
	return hash, nil
}

func (cp *auditCheckpoint) validateSummary() error {
	s := &cp.Report.Summary
	// Check the saved bounds before extending a report to a newer tip.
	count := max(int64(0), int64(cp.CompletedHeight)-int64(cp.StartHeight)+1)
	if s.StartHeight != cp.StartHeight || s.EndHeight != cp.EndHeight || s.TipHeight != cp.TipHeight ||
		s.AuditedBlocks != count {
		return errors.New("checkpoint report does not match the saved block range")
	}
	if s.ReapBlocks < 0 || s.ReapBlocks > count || s.MaxReapInputs < 0 || s.MaxBlockTxs < 0 ||
		(count == 0 && s.MaxBlockTxs != 0) || int64(len(s.HeavyReapBlocks)) > s.ReapBlocks ||
		(s.ReapBlocks == 0 && s.MaxReapInputs != 0) ||
		(s.ReapBlocks > 0 && (s.MaxReapInputs == 0 || s.MaxBlockTxs < 2)) {
		return errors.New("invalid checkpoint block statistics")
	}
	for i, row := range s.HeavyReapBlocks {
		if row.Height < cp.StartHeight || row.Height > cp.CompletedHeight ||
			(i > 0 && row.Height <= s.HeavyReapBlocks[i-1].Height) ||
			row.Inputs <= 0 || row.Inputs > s.MaxReapInputs {
			return fmt.Errorf("invalid checkpoint heavy REAP block %d", i)
		}
		if _, err := parseFullHash(row.TxID); err != nil {
			return fmt.Errorf("checkpoint heavy REAP block %d transaction: %w", i, err)
		}
	}
	// Subtraction after ordering avoids overflow on inconsistent totals.
	if (count == 0 && s.IssueCount != 0) || s.ConsensusIssueCount < 0 || s.ConsensusIssueCount > s.IssueCount ||
		s.AuditIssueCount != s.IssueCount-s.ConsensusIssueCount ||
		int64(len(cp.Report.FirstIssues)) > s.IssueCount {
		return errors.New("inconsistent checkpoint issue totals")
	}
	return nil
}

func (cp *auditCheckpoint) validateSamples() error {
	s := &cp.Report.Summary
	var consensus, audit int64
	previous := cp.StartHeight
	for i, issue := range cp.Report.FirstIssues {
		if issue.Height < previous || issue.Height > cp.CompletedHeight || issue.Kind == "" ||
			(i > 0 && issue.Height == previous && issue.BlockHash != cp.Report.FirstIssues[i-1].BlockHash) ||
			(issue.Height == cp.CompletedHeight && issue.BlockHash != cp.PrevHash) {
			return fmt.Errorf("inconsistent checkpoint issue %d", i)
		}
		if _, err := parseFullHash(issue.BlockHash); err != nil {
			return fmt.Errorf("checkpoint issue %d block: %w", i, err)
		}
		if issue.TxID != "" {
			if _, err := parseFullHash(issue.TxID); err != nil {
				return fmt.Errorf("checkpoint issue %d transaction: %w", i, err)
			}
		}
		switch issue.Category {
		case "consensus":
			consensus++
		case "audit":
			audit++
		default:
			return fmt.Errorf("unknown checkpoint issue category %q", issue.Category)
		}
		previous = issue.Height
	}
	if consensus > s.ConsensusIssueCount || audit > s.AuditIssueCount {
		return errors.New("checkpoint samples exceed reported issue categories")
	}
	return nil
}

func loadCheckpoint(cfg *config, net *chaincfg.Params, tipHeight int32) (*replayAuditor, int32, error) {
	path := filepath.Clean(cfg.CheckpointFile)
	payload, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, -1, nil
	}
	if err != nil {
		return nil, -1, fmt.Errorf("read checkpoint: %w", err)
	}
	// Zero is a valid height. Preseed negative values so missing or null
	// fields cannot be mistaken for an explicit genesis boundary.
	cp := auditCheckpoint{StartHeight: -1, EndHeight: -1, TipHeight: -1, CompletedHeight: -1}
	cp.Report.Summary = auditSummary{
		StartHeight: -1, EndHeight: -1, TipHeight: -1, AuditedBlocks: -1, ReapBlocks: -1,
		MaxReapInputs: -1, MaxBlockTxs: -1, IssueCount: -1, ConsensusIssueCount: -1, AuditIssueCount: -1,
	}
	if err := json.Unmarshal(payload, &cp); err != nil {
		return nil, -1, fmt.Errorf("decode checkpoint: %w", err)
	}
	prevHash, err := cp.validateHeader(cfg, net)
	if err != nil {
		return nil, -1, err
	}

	if err := cp.validateSummary(); err != nil {
		return nil, -1, err
	}
	if err := cp.validateSamples(); err != nil {
		return nil, -1, err
	}
	cp.Report.FirstIssues = cp.Report.FirstIssues[:min(len(cp.Report.FirstIssues), cfg.MaxIssues)]
	accumulatorBytes, err := hex.DecodeString(cp.Accumulator)
	if err != nil {
		return nil, -1, fmt.Errorf("decode checkpoint accumulator: %w", err)
	}
	accumulator := expiryindex.NewMuHash()
	if err := accumulator.Deserialize(accumulatorBytes); err != nil {
		return nil, -1, fmt.Errorf("restore checkpoint accumulator: %w", err)
	}
	liveUTXOs, err := restoreCheckpointUTXOs(cp.LiveUTXOs, cp.CompletedHeight)
	if err != nil {
		return nil, -1, err
	}
	if cp.LiveCRC != nil {
		checksum, err := liveChecksum(cp.LiveUTXOs)
		if err != nil {
			return nil, -1, fmt.Errorf("checksum checkpoint: %w", err)
		}
		if checksum != *cp.LiveCRC {
			return nil, -1, errors.New("checkpoint live UTXO checksum mismatch")
		}
	}
	// The saved accumulator and the live rows must describe the same
	// set of outpoints and expiry heights. Rebuild once on resume, not
	// once per block. The stored accumulator can include prior removals,
	// so compare digests rather than its serialized representation.
	expiryParams := chaincfg.GetExpiryParams(net)
	check := expiryindex.NewMuHash()
	if expiryParams != nil {
		for op, row := range liveUTXOs {
			key := expiryParams.CalculateExpiryKey(row.BlockHeight)
			check.Add(encodeAccumulatorEntry(op, key))
		}
	}
	if check.Digest() != accumulator.Digest() {
		return nil, -1, errors.New("checkpoint live UTXOs disagree with the expiry accumulator")
	}
	cp.Report.Summary.EndHeight = cfg.EndHeight
	cp.Report.Summary.TipHeight = tipHeight
	return &replayAuditor{
		cfg:          cfg,
		net:          net,
		expiryParams: expiryParams,
		reapParams:   reap.DefaultREAPParamsForNet(net, reap.SortModeStrict),
		liveUTXOs:    liveUTXOs,
		accumulator:  accumulator,
		report:       cp.Report,
		prevHash:     prevHash,
	}, cp.CompletedHeight, nil
}

func checkpointUTXOs(utxos map[wire.OutPoint]*trackedUTXO) []checkpointUTXO {
	out := make([]checkpointUTXO, 0, len(utxos))
	for _, utxo := range utxos {
		script := hex.EncodeToString(utxo.PkScript)
		out = append(out, checkpointUTXO{
			Hash:        utxo.OutPoint.Hash.String(),
			Index:       &utxo.OutPoint.Index,
			Value:       &utxo.Value,
			PkScript:    &script,
			BlockHeight: utxo.BlockHeight,
			IsCoinbase:  &utxo.IsCoinbase,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Hash != out[j].Hash {
			return out[i].Hash < out[j].Hash
		}
		return *out[i].Index < *out[j].Index
	})
	return out
}

func restoreCheckpointUTXOs(entries []checkpointUTXO, completed int32) (map[wire.OutPoint]*trackedUTXO, error) {
	out := make(map[wire.OutPoint]*trackedUTXO, len(entries))
	for i, entry := range entries {
		if entry.Index == nil || entry.Value == nil || entry.PkScript == nil || entry.IsCoinbase == nil {
			return nil, fmt.Errorf("incomplete checkpoint UTXO %d", i)
		}
		if *entry.Value < 0 || *entry.Value > btcutil.MaxSatoshi || entry.BlockHeight <= 0 || entry.BlockHeight > completed {
			return nil, fmt.Errorf("invalid value or height for checkpoint UTXO %d", i)
		}
		hash, err := parseFullHash(entry.Hash)
		if err != nil {
			return nil, fmt.Errorf("decode checkpoint UTXO %d hash: %w", i, err)
		}
		script, err := hex.DecodeString(*entry.PkScript)
		if err != nil || txscript.IsUnspendable(script) {
			return nil, fmt.Errorf("invalid script for live checkpoint UTXO %d", i)
		}
		op := wire.OutPoint{Hash: *hash, Index: *entry.Index}
		if _, ok := out[op]; ok {
			return nil, fmt.Errorf("duplicate checkpoint outpoint %s", op)
		}
		out[op] = &trackedUTXO{
			OutPoint: op, Value: *entry.Value, PkScript: script, BlockHeight: entry.BlockHeight, IsCoinbase: *entry.IsCoinbase,
		}
	}
	return out, nil
}

func (a *replayAuditor) auditBlock(block *wire.MsgBlock, height int32, countInReport bool) error {
	blockHash := block.BlockHash()
	blockHashStr := blockHash.String()

	if countInReport {
		a.report.Summary.AuditedBlocks++
		if len(block.Transactions) > a.report.Summary.MaxBlockTxs {
			a.report.Summary.MaxBlockTxs = len(block.Transactions)
		}
	}

	a.prevHash = &blockHash

	if len(block.Transactions) == 0 {
		a.addIssue("consensus", height, blockHashStr, "", "missing_coinbase",
			"block has no transactions")
		return nil
	}
	if !blockchain.IsCoinBaseTx(block.Transactions[0]) {
		a.addIssue("consensus", height, blockHashStr, block.Transactions[0].TxHash().String(),
			"first_tx_not_coinbase", "first transaction is not coinbase")
	}
	for i := 1; i < len(block.Transactions); i++ {
		if blockchain.IsCoinBaseTx(block.Transactions[i]) {
			a.addIssue("consensus", height, blockHashStr, block.Transactions[i].TxHash().String(),
				"multiple_coinbase", fmt.Sprintf("extra coinbase found at index %d", i))
		}
	}

	a.auditExpiryCommitment(block.Transactions[0], height, blockHashStr)

	reapActive := a.expiryParams != nil && height >= a.expiryParams.EnableAtHeight
	// Only a comparison against an actual REAP transaction needs the
	// pre-block candidate set. Capture it before applying any inputs.
	if countInReport && reapActive && a.cfg.CheckReapSelection {
		a.auditSelection(block.Transactions[1:], height, blockHashStr)
	}
	reapCount := 0
	for i, tx := range block.Transactions {
		isReap := reapActive && i > 0 && reap.IsLikelyREAPTx(tx)
		if isReap {
			txHashStr := tx.TxHash().String()
			reapCount++
			if reapCount == 2 && height >= a.expiryParams.ReapConsensusAtHeight {
				a.addIssue("consensus", height, blockHashStr, txHashStr,
					"multiple_reap_txs", "block contains more than one REAP transaction")
			}
		}
		a.auditTransaction(tx, height, blockHashStr, isReap)
		if isReap {
			atCap := a.auditReapTx(tx, height, blockHashStr)
			if countInReport {
				s := &a.report.Summary
				if reapCount == 1 {
					s.ReapBlocks++
				}
				s.MaxReapInputs = max(s.MaxReapInputs, len(tx.TxIn))
				n := len(s.HeavyReapBlocks)
				if atCap && (n == 0 || s.HeavyReapBlocks[n-1].Height != height) {
					s.HeavyReapBlocks = append(s.HeavyReapBlocks, heavyReapBlock{
						Height: height, Inputs: len(tx.TxIn), TxID: tx.TxHash().String(),
					})
				}
			}
		}
		if err := a.applyTransaction(tx, height); err != nil {
			return err
		}
	}
	return nil
}

func (a *replayAuditor) auditExpiryCommitment(coinbase *wire.MsgTx, height int32, blockHash string) {
	if a.expiryParams == nil || height < a.expiryParams.ExpiryCommitmentEnableAtHeight {
		return
	}

	coinbaseTx := btcutil.NewTx(coinbase)
	count := expiryindex.CountExpiryCommitments(coinbaseTx)
	if count > 1 {
		a.addIssue("consensus", height, blockHash, coinbase.TxHash().String(),
			"expiry_commitment_count", fmt.Sprintf("expected exactly 1 expiry commitment, got %d", count))
		return
	}

	version, root, found := expiryindex.ExtractExpiryCommitment(coinbaseTx)
	if !found {
		a.addIssue("consensus", height, blockHash, coinbase.TxHash().String(),
			"missing_expiry_commitment", "coinbase is missing the required expiry commitment")
		return
	}
	if version != expiryindex.ExpiryCommitmentVersion {
		a.addIssue("consensus", height, blockHash, coinbase.TxHash().String(),
			"expiry_commitment_version", fmt.Sprintf("got version=%d want version=%d",
				version, expiryindex.ExpiryCommitmentVersion))
	}
	expectedRoot := a.accumulator.Digest()
	if root != expectedRoot {
		a.addIssue("consensus", height, blockHash, coinbase.TxHash().String(),
			"expiry_commitment_root", fmt.Sprintf("got=%x want=%x", root, expectedRoot))
	}
}

func (a *replayAuditor) auditTransaction(tx *wire.MsgTx, height int32, blockHash string, isReap bool) {
	if blockchain.IsCoinBaseTx(tx) {
		return
	}

	for _, txIn := range tx.TxIn {
		utxo, ok := a.liveUTXOs[txIn.PreviousOutPoint]
		if !ok {
			a.addIssue("consensus", height, blockHash, tx.TxHash().String(),
				"missing_prevout", fmt.Sprintf("missing prevout %s", txIn.PreviousOutPoint))
			continue
		}

		if utxo.IsCoinbase {
			blocksSincePrev := height - utxo.BlockHeight
			if blocksSincePrev < int32(a.net.CoinbaseMaturity) {
				a.addIssue("consensus", height, blockHash, tx.TxHash().String(),
					"immature_coinbase_spend", fmt.Sprintf("prevout %s from height %d spent at height %d before maturity %d",
						txIn.PreviousOutPoint, utxo.BlockHeight, height, a.net.CoinbaseMaturity))
			}
		}

		expired := a.isExpiredAtHeight(utxo, height)
		if isReap && !expired {
			a.addIssue("consensus", height, blockHash, tx.TxHash().String(),
				"reap_spends_live_utxo", fmt.Sprintf("prevout %s is not expired", txIn.PreviousOutPoint))
		}
		if !isReap && expired {
			a.addIssue("consensus", height, blockHash, tx.TxHash().String(),
				"nonreap_spends_expired_utxo", fmt.Sprintf("prevout %s is expired", txIn.PreviousOutPoint))
		}
	}
}

// auditReapLimits reports whether the last input reached an active cap.
func (a *replayAuditor) auditReapLimits(tx *wire.MsgTx, height int32, blockHash, txID string) bool {
	p := a.expiryParams
	if p.ReapMaxWeight > 0 {
		w := blockchain.GetTransactionWeight(btcutil.NewTx(tx))
		if w > p.ReapMaxWeight {
			a.addIssue("consensus", height, blockHash, txID, "reap_max_weight",
				fmt.Sprintf("weight %d exceeds %d", w, p.ReapMaxWeight))
		}
	}
	if p.ReapDustMaxInputs <= 0 {
		if p.ReapMaxInputs > 0 && len(tx.TxIn) > p.ReapMaxInputs {
			a.addIssue("consensus", height, blockHash, txID, "reap_max_inputs",
				fmt.Sprintf("got %d inputs want <= %d", len(tx.TxIn), p.ReapMaxInputs))
		}
		return p.ReapMaxInputs > 0 && len(tx.TxIn) == p.ReapMaxInputs
	}

	// Once either tier fills, no input from either tier may follow.
	var dust, normal int
	for i, in := range tx.TxIn {
		u := a.liveUTXOs[in.PreviousOutPoint]
		if u == nil {
			// auditTransaction reports missing outputs. Their tier is unknown.
			return false
		}
		isDust := u.Value > 0 && u.Value < p.ReapDustThresholdSat
		if dust >= p.ReapDustMaxInputs || normal >= p.ReapMaxInputs {
			kind := "reap_after_tier_cap"
			if isDust && dust >= p.ReapDustMaxInputs {
				kind = "reap_dust_max_inputs"
			} else if !isDust && normal >= p.ReapMaxInputs {
				kind = "reap_max_inputs"
			}
			a.addIssue("consensus", height, blockHash, txID, kind,
				fmt.Sprintf("input %d follows %d dust and %d normal inputs", i, dust, normal))
			return false
		}
		if isDust {
			dust++
		} else {
			normal++
		}
	}
	return dust == p.ReapDustMaxInputs || normal == p.ReapMaxInputs
}

func (a *replayAuditor) auditReapTx(tx *wire.MsgTx, height int32, blockHash string) bool {
	if a.expiryParams == nil {
		return false
	}
	txHashStr := tx.TxHash().String()
	atCap := height >= a.expiryParams.ReapConsensusAtHeight &&
		a.auditReapLimits(tx, height, blockHash, txHashStr)

	if len(tx.TxOut) == 0 {
		a.addIssue("consensus", height, blockHash, txHashStr,
			"reap_missing_marker", "REAP transaction has no outputs")
		return false
	}
	payload, ok := reap.ExtractMarkerPayload(tx.TxOut[len(tx.TxOut)-1].PkScript)
	if !ok {
		a.addIssue("consensus", height, blockHash, txHashStr,
			"reap_marker_parse", "unable to decode REAP marker output")
	} else {
		markerHeight, markerCount, markerDigest, err := parseReapMarker(payload)
		if err != nil {
			a.addIssue("consensus", height, blockHash, txHashStr,
				"reap_marker_payload", err.Error())
		} else {
			if markerHeight != height {
				a.addIssue("consensus", height, blockHash, txHashStr,
					"reap_marker_height", fmt.Sprintf("got %d want %d", markerHeight, height))
			}
			if markerCount != len(tx.TxIn) {
				a.addIssue("consensus", height, blockHash, txHashStr,
					"reap_marker_count", fmt.Sprintf("got %d want %d", markerCount, len(tx.TxIn)))
			}
			digest := reap.MarkerDigest(outPointsFromTx(tx))
			if markerDigest != digest {
				a.addIssue("consensus", height, blockHash, txHashStr,
					"reap_marker_digest", fmt.Sprintf("got %s want %s", markerDigest, digest))
			}
		}
	}

	if height >= a.expiryParams.ReapConsensusAtHeight {
		for i := 1; i < len(tx.TxIn); i++ {
			prev := a.liveUTXOs[tx.TxIn[i-1].PreviousOutPoint]
			cur := a.liveUTXOs[tx.TxIn[i].PreviousOutPoint]
			if prev == nil || cur == nil {
				continue
			}
			if blockchain.CompareReapCandidates(a.makeCandidate(prev), a.makeCandidate(cur)) > 0 {
				a.addIssue("consensus", height, blockHash, txHashStr,
					"reap_input_order", fmt.Sprintf("inputs out of canonical order at positions %d and %d", i-1, i))
				break
			}
		}
	}

	a.auditRefunds(tx, height, blockHash, txHashStr)
	return atCap
}

// auditRefunds compares the aggregate payment to each script, allowing
// several outputs to pay the same script.
func (a *replayAuditor) auditRefunds(tx *wire.MsgTx, height int32, blockHash, txHashStr string) {
	expectedRefunds := make(map[string]int64)
	complete := true
	var expectedRefundTotal int64
	for _, txIn := range tx.TxIn {
		utxo, ok := a.liveUTXOs[txIn.PreviousOutPoint]
		if !ok {
			complete = false
			break
		}
		tax := reapTax(utxo.Value, a.expiryParams)
		refund := utxo.Value - tax
		refund, _ = applyDustRule(utxo.Value, refund, tax, a.expiryParams)
		if refund > 0 {
			expectedRefunds[string(utxo.PkScript)] += refund
		}
		expectedRefundTotal += refund
	}

	actualRefunds := make(map[string]int64)
	var actualRefundTotal int64
	for _, txOut := range tx.TxOut[:len(tx.TxOut)-1] {
		if txOut.Value <= 0 {
			a.addIssue("consensus", height, blockHash, txHashStr,
				"reap_refund_output_value", "refund outputs must be positive")
		}
		actualRefunds[string(txOut.PkScript)] += txOut.Value
		actualRefundTotal += txOut.Value
	}
	// Output signs are independently checkable. A missing input,
	// already reported by auditTransaction, leaves totals unknown.
	if !complete {
		return
	}
	if actualRefundTotal != expectedRefundTotal {
		a.addIssue("consensus", height, blockHash, txHashStr,
			"reap_refund_total", fmt.Sprintf("got %d want %d", actualRefundTotal, expectedRefundTotal))
	}
	if len(actualRefunds) != len(expectedRefunds) {
		a.addIssue("consensus", height, blockHash, txHashStr,
			"reap_refund_set_size", fmt.Sprintf("got %d want %d", len(actualRefunds), len(expectedRefunds)))
		return
	}
	// Keep the sampled script stable across fresh and resumed audits.
	var first string
	found := false
	for script, expected := range expectedRefunds {
		if actualRefunds[script] != expected && (!found || script < first) {
			first, found = script, true
		}
	}
	if found {
		a.addIssue("consensus", height, blockHash, txHashStr,
			"reap_refund_distribution", fmt.Sprintf("script=%x got=%d want=%d",
				first, actualRefunds[first], expectedRefunds[first]))
	}
}

func (a *replayAuditor) applyTransaction(tx *wire.MsgTx, height int32) error {
	isCoinbase := blockchain.IsCoinBaseTx(tx)
	if !isCoinbase {
		for _, txIn := range tx.TxIn {
			if utxo, ok := a.liveUTXOs[txIn.PreviousOutPoint]; ok {
				delete(a.liveUTXOs, txIn.PreviousOutPoint)
				if a.expiryParams != nil {
					a.accumulator.Remove(encodeAccumulatorEntry(utxo.OutPoint, a.expiryParams.CalculateExpiryKey(utxo.BlockHeight)))
				}
			}
		}
	}

	txHash := tx.TxHash()
	for i, txOut := range tx.TxOut {
		if txscript.IsUnspendable(txOut.PkScript) {
			continue
		}

		op := wire.OutPoint{Hash: txHash, Index: uint32(i)}
		if height == 0 && isCoinbase {
			// Bitcoin consensus treats the genesis coinbase as unspendable.
			// OBTC expiry state therefore excludes it from both the live UTXO
			// set and the expiry commitment accumulator.
			continue
		}

		// On expiry networks a replacement would leave the old entry
		// in the accumulator and make the next checkpoint inconsistent.
		if a.expiryParams != nil && a.liveUTXOs[op] != nil {
			return fmt.Errorf("transaction at height %d replaces live output %s", height, op)
		}
		a.liveUTXOs[op] = &trackedUTXO{
			OutPoint:    op,
			Value:       txOut.Value,
			PkScript:    append([]byte(nil), txOut.PkScript...),
			BlockHeight: height,
			IsCoinbase:  isCoinbase,
		}
		if a.expiryParams != nil {
			a.accumulator.Add(encodeAccumulatorEntry(op, a.expiryParams.CalculateExpiryKey(height)))
		}
	}
	return nil
}

func (a *replayAuditor) auditSelection(txs []*wire.MsgTx, height int32, blockHash string) {
	if !slices.ContainsFunc(txs, reap.IsLikelyREAPTx) {
		return
	}
	prefix, expected, err := a.expectedReapInputs(height)
	if err != nil {
		a.addIssue("audit", height, blockHash, "", "reap_selection_error", err.Error())
		return
	}
	for _, tx := range txs {
		if !reap.IsLikelyREAPTx(tx) {
			continue
		}
		actual := outPointsFromTx(tx)
		if slices.Equal(actual, expected) {
			continue
		}
		// Missing, live and over-limit inputs are diagnosed by the
		// transaction checks, without assuming their selection order.
		if len(actual) > len(prefix) || slices.ContainsFunc(actual, func(op wire.OutPoint) bool {
			return !a.isExpiredAtHeight(a.liveUTXOs[op], height)
		}) {
			continue
		}
		// The protocol allows a shorter prefix. A miner may select
		// fewer entries than the default policy, but cannot skip an
		// earlier eligible output once the prefix rule is active.
		if height >= a.expiryParams.ReapConsensusAtHeight {
			if i := firstPrefixMismatch(actual, prefix); i >= 0 {
				a.addIssue("consensus", height, blockHash, tx.TxHash().String(), "reap_global_prefix",
					fmt.Sprintf("input %d got %s want %s", i, actual[i], prefix[i].OutPoint))
				continue
			}
		}
		a.addIssue("audit", height, blockHash, tx.TxHash().String(), "reap_selection_mismatch",
			fmt.Sprintf("actual_inputs=%d expected_inputs=%d", len(actual), len(expected)))
	}
}

func firstPrefixMismatch(actual []wire.OutPoint, prefix []blockchain.ReapPrefixCandidate) int {
	for i, op := range actual {
		if prefix[i].OutPoint != op {
			return i
		}
	}
	return -1
}

// candidateHeap keeps the largest member of the retained prefix at
// the root. The full expired set can be much larger than the input cap.
type candidateHeap []blockchain.ReapPrefixCandidate

func (h candidateHeap) Len() int           { return len(h) }
func (h candidateHeap) Less(i, j int) bool { return blockchain.CompareReapCandidates(h[i], h[j]) > 0 }
func (h candidateHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *candidateHeap) Push(x any)        { *h = append(*h, x.(blockchain.ReapPrefixCandidate)) }
func (h *candidateHeap) Pop() any {
	last := len(*h) - 1
	item := (*h)[last]
	*h = (*h)[:last]
	return item
}

func (a *replayAuditor) candidatePrefix(height int32) []blockchain.ReapPrefixCandidate {
	limit := min(a.reapParams.PrefixCandidateLimit(), len(a.liveUTXOs))
	if limit == 0 {
		return nil
	}
	prefix := make(candidateHeap, 0, limit)
	for _, utxo := range a.liveUTXOs {
		if !a.isExpiredAtHeight(utxo, height) {
			continue
		}
		item := a.makeCandidate(utxo)
		if len(prefix) < limit {
			prefix = append(prefix, item)
			if len(prefix) == limit && limit < len(a.liveUTXOs) {
				heap.Init(&prefix)
			}
		} else if blockchain.CompareReapCandidates(item, prefix[0]) < 0 {
			prefix[0] = item
			heap.Fix(&prefix, 0)
		}
	}
	slices.SortFunc(prefix, blockchain.CompareReapCandidates)
	return prefix
}

func (a *replayAuditor) expectedReapInputs(height int32) ([]blockchain.ReapPrefixCandidate, []wire.OutPoint, error) {
	if a.expiryParams == nil || height < a.expiryParams.EnableAtHeight {
		return nil, nil, nil
	}

	candidates := a.candidatePrefix(height)
	// Compare against the node's default policy. Miners may choose a
	// smaller block budget, so a different choice is an audit finding.
	p := a.reapParams
	plan, err := reap.SelectPrefixCandidates(context.Background(), height, candidates, p)
	if err != nil || len(plan.Inputs) == 0 {
		return candidates, nil, err
	}
	view := blockchain.NewUtxoViewpoint()
	for _, op := range plan.Inputs {
		u := a.liveUTXOs[op]
		view.Entries()[op] = blockchain.NewUtxoEntry(wire.NewTxOut(u.Value, u.PkScript), u.BlockHeight, u.IsCoinbase)
	}
	tx, trimmed, _, err := reap.BuildBudgetedBlueprint(plan, view, p, 0)
	if err != nil || tx == nil {
		return candidates, nil, err
	}
	return candidates, trimmed.Inputs, nil
}

func (a *replayAuditor) isExpiredAtHeight(utxo *trackedUTXO, spendHeight int32) bool {
	if utxo == nil || a.expiryParams == nil || spendHeight < a.expiryParams.EnableAtHeight {
		return false
	}
	// An expiry key may exceed the largest representable chain height.
	return uint64(spendHeight) >= a.expiryParams.CalculateExpiryKey(utxo.BlockHeight)
}

func (a *replayAuditor) makeCandidate(utxo *trackedUTXO) blockchain.ReapPrefixCandidate {
	return blockchain.ReapPrefixCandidate{
		OutPoint: utxo.OutPoint, ExpiryKey: a.expiryParams.CalculateExpiryKey(utxo.BlockHeight), Amount: utxo.Value,
	}
}

func (a *replayAuditor) addIssue(category string, height int32, blockHash, txid, kind, detail string) {
	a.report.Summary.IssueCount++
	switch category {
	case "consensus":
		a.report.Summary.ConsensusIssueCount++
	default:
		a.report.Summary.AuditIssueCount++
	}
	// A prior run may have retained fewer examples. Raising the cap
	// cannot recover that gap, so never present later issues as the first.
	n := len(a.report.FirstIssues)
	if n < a.cfg.MaxIssues && int64(n) == a.report.Summary.IssueCount-1 {
		a.report.FirstIssues = append(a.report.FirstIssues, auditIssue{
			Category:  category,
			Height:    height,
			BlockHash: blockHash,
			TxID:      txid,
			Kind:      kind,
			Detail:    detail,
		})
	}
}

func parseReapMarker(payload string) (int32, int, string, error) {
	parts := strings.Split(payload, ":")
	if len(parts) != 4 || parts[0] != "REAP" {
		return 0, 0, "", fmt.Errorf("invalid REAP marker payload %q", payload)
	}
	height, err := strconv.ParseInt(parts[1], 10, 32)
	if err != nil {
		return 0, 0, "", fmt.Errorf("invalid REAP marker height: %w", err)
	}
	count, err := strconv.Atoi(parts[2])
	if err != nil {
		return 0, 0, "", fmt.Errorf("invalid REAP marker count: %w", err)
	}
	if _, err := hex.DecodeString(parts[3]); err != nil {
		return 0, 0, "", fmt.Errorf("invalid REAP marker digest: %w", err)
	}
	return int32(height), count, parts[3], nil
}

func outPointsFromTx(tx *wire.MsgTx) []wire.OutPoint {
	out := make([]wire.OutPoint, 0, len(tx.TxIn))
	for _, txIn := range tx.TxIn {
		out = append(out, txIn.PreviousOutPoint)
	}
	return out
}

func reapTax(value int64, params *chaincfg.ExpiryParams) int64 {
	if params == nil || value <= 0 || params.ReapTaxNumerator <= 0 || params.ReapTaxDenominator <= 0 {
		return 0
	}
	return (value * params.ReapTaxNumerator) / params.ReapTaxDenominator
}

func applyDustRule(value, refund, tax int64, params *chaincfg.ExpiryParams) (int64, int64) {
	if params == nil || params.ReapDustThresholdSat <= 0 {
		return refund, tax
	}
	if value > 0 && value < params.ReapDustThresholdSat {
		return 0, value
	}
	return refund, tax
}

func encodeAccumulatorEntry(op wire.OutPoint, expiryKey uint64) []byte {
	data := make([]byte, 44)
	copy(data[0:32], op.Hash[:])
	binary.LittleEndian.PutUint32(data[32:36], op.Index)
	binary.BigEndian.PutUint64(data[36:44], expiryKey)
	return data
}

func printText(out *validationfile.Printer, report *auditReport) {
	out.Printf("network=%s\n", report.Summary.Network)
	out.Printf("range=%d..%d\n", report.Summary.StartHeight, report.Summary.EndHeight)
	out.Printf("tip_height=%d\n", report.Summary.TipHeight)
	out.Printf("audited_blocks=%d\n", report.Summary.AuditedBlocks)
	out.Printf("reap_blocks=%d\n", report.Summary.ReapBlocks)
	out.Printf("max_reap_inputs=%d\n", report.Summary.MaxReapInputs)
	out.Printf("max_block_txs=%d\n", report.Summary.MaxBlockTxs)
	out.Printf("issue_count=%d\n", report.Summary.IssueCount)
	out.Printf("consensus_issue_count=%d\n", report.Summary.ConsensusIssueCount)
	out.Printf("audit_issue_count=%d\n", report.Summary.AuditIssueCount)
	// The issue limit controls retained examples only.
	if report.Summary.IssueCount == 0 {
		out.Printf("status=pass\n")
		return
	}
	out.Printf("status=fail\n")
	if len(report.FirstIssues) == 0 {
		return
	}
	out.Printf("first_issues:\n")
	for _, issue := range report.FirstIssues {
		out.Printf("- [%s] height=%d block=%s tx=%s kind=%s detail=%s\n",
			issue.Category, issue.Height, issue.BlockHash, issue.TxID, issue.Kind, issue.Detail)
	}
}

func outputReport(cfg *config, report *auditReport, stdout io.Writer) error {
	if cfg.OutputFile != "" {
		// At startup neither file may exist. Once a checkpoint has
		// been written, SameFile can detect aliases on filesystems
		// that ignore case or normalize file names.
		if err := validationfile.CheckDistinct(cfg.OutputFile, cfg.CheckpointFile); err != nil {
			return err
		}
		if err := validationfile.WriteJSON(cfg.OutputFile, report); err != nil {
			return fmt.Errorf("write JSON report: %w", err)
		}
	}
	out := bufio.NewWriter(stdout)
	if cfg.JSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return fmt.Errorf("encode report: %w", err)
		}
	} else {
		printer := validationfile.Printer{Out: out}
		printText(&printer, report)
		if err := printer.Err(); err != nil {
			return fmt.Errorf("write report to stdout: %w", err)
		}
	}
	if err := out.Flush(); err != nil {
		return fmt.Errorf("write report to stdout: %w", err)
	}
	return nil
}
