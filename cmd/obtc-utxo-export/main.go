// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/rpcclient"
)

type config struct {
	Network          string
	Source           string
	RPCServer        string
	RPCUser          string
	RPCPass          string
	RPCCert          string
	NoTLS            bool
	DBType           string
	DBPath           string
	DBNet            string
	ForkHeight       int
	ForkHash         string
	OutDir           string
	InputPath        string
	PageSize         int
	StartHeight      int
	EndHeight        int
	EndHeightSet     bool
	AllowMovingTip   bool
	AllowStaleUTXO   bool
	AggregatePreview bool
	PreviewWorkDir   string
	PreviewShardSpan int
	ReapStartHeight  int
	NoPreview        bool
}

func main() {
	os.Exit(command(os.Args[1:], os.Stdout, os.Stderr))
}

func command(args []string, stdout, stderr io.Writer) int {
	cfg, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "configuration error: %v\n", err)
		return 2
	}
	if err := runWithOutput(cfg, stdout); err != nil {
		fmt.Fprintf(stderr, "obtc-utxo-export: %v\n", err)
		return 1
	}
	return 0
}

func parseFlags(args []string, stderr io.Writer) (*config, error) {
	cfg := &config{
		Network:     "obtcmainnet",
		Source:      "rpc",
		DBType:      "ffldb",
		DBNet:       "mainnet",
		ForkHeight:  -1,
		OutDir:      ".",
		StartHeight: 0,
	}
	fs := flag.NewFlagSet("obtc-utxo-export", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.Network, "network", cfg.Network, "network: obtcmainnet|obtcmainnet72h|obtctestnet|obtcregtest")
	fs.StringVar(&cfg.Source, "source", cfg.Source, "export source: rpc|btcd-db")
	fs.StringVar(&cfg.RPCServer, "rpcserver", "", "RPC server host:port")
	fs.StringVar(&cfg.RPCUser, "rpcuser", "", "RPC username")
	fs.StringVar(&cfg.RPCPass, "rpcpass", "", "RPC password")
	fs.StringVar(&cfg.RPCCert, "rpccert", "", "RPC TLS certificate")
	fs.BoolVar(&cfg.NoTLS, "notls", false, "disable RPC TLS")
	fs.StringVar(&cfg.DBType, "dbtype", cfg.DBType, "database backend for --source=btcd-db")
	fs.StringVar(&cfg.DBPath, "dbpath", "", "path to blocks database directory for --source=btcd-db")
	fs.StringVar(&cfg.DBNet, "dbnet", cfg.DBNet, "database network for --source=btcd-db: mainnet|testnet3|testnet4|regtest|simnet")
	fs.IntVar(&cfg.ForkHeight, "fork-height", cfg.ForkHeight, "required BTC fork anchor height for --source=btcd-db")
	fs.StringVar(&cfg.ForkHash, "fork-hash", "", "required BTC fork anchor hash for --source=btcd-db")
	fs.StringVar(&cfg.OutDir, "outdir", cfg.OutDir, "output directory")
	fs.StringVar(&cfg.InputPath, "input", "", "existing utxo-expiry-snapshot JSONL gzip file for offline preview")
	fs.IntVar(&cfg.PageSize, "page-size", 0, "listexpiring page size; defaults to network batch limit")
	fs.IntVar(&cfg.StartHeight, "start-height", cfg.StartHeight, "expiry height scan start")
	fs.IntVar(&cfg.EndHeight, "end-height", -1, "expiry height scan end; defaults to snapshot height + expiry window")
	fs.BoolVar(&cfg.AllowMovingTip, "allow-moving-tip", false, "allow export even if chain tip changes while scanning")
	fs.BoolVar(&cfg.AllowStaleUTXO, "allow-stale-utxo", false, "allow direct DB export when the flushed UTXO state hash does not match the best chain hash")
	fs.BoolVar(&cfg.AggregatePreview, "aggregate-preview", false, "write memory-bounded aggregate REAP preview instead of private txid/vout detail")
	fs.StringVar(&cfg.PreviewWorkDir, "preview-workdir", "", "temporary directory for aggregate preview shards; defaults to --outdir")
	fs.IntVar(&cfg.PreviewShardSpan, "preview-shard-span", 4096, "expiry-height span per aggregate preview shard")
	fs.IntVar(&cfg.ReapStartHeight, "reap-start-height", -1, "first chain height allowed to include REAP; defaults to the network activation delay after --fork-height")
	fs.BoolVar(&cfg.NoPreview, "no-preview", false, "export UTXO snapshot only")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() != 0 {
		return nil, errors.New("unexpected positional arguments")
	}
	params, err := resolveParams(cfg.Network)
	if err != nil {
		return nil, err
	}
	cfg.Network = params.Name
	if cfg.InputPath != "" && cfg.NoPreview {
		return nil, errors.New("--input requires preview output")
	}
	cfg.EndHeightSet = cfg.EndHeight >= 0
	if cfg.ForkHeight < -1 || cfg.ForkHeight > math.MaxInt32 {
		return nil, errors.New("--fork-height is outside the chain height range")
	}
	if err := cfg.validateRange(); err != nil {
		return nil, err
	}
	cfg.Source = strings.ToLower(strings.TrimSpace(cfg.Source))
	if cfg.Source == "direct-db" {
		cfg.Source = "btcd-db"
	}
	if cfg.InputPath == "" {
		switch cfg.Source {
		case "rpc":
			if cfg.RPCUser == "" || cfg.RPCPass == "" {
				return nil, errors.New("--rpcuser and --rpcpass are required for RPC export")
			}
		case "btcd-db":
			if cfg.DBPath == "" {
				return nil, errors.New("--dbpath is required for --source=btcd-db")
			}
			if cfg.ForkHeight < 0 {
				return nil, errors.New("--fork-height is required for --source=btcd-db")
			}
			if strings.TrimSpace(cfg.ForkHash) == "" {
				return nil, errors.New("--fork-hash is required for --source=btcd-db")
			}
		default:
			return nil, fmt.Errorf("unsupported --source %q", cfg.Source)
		}
	}
	if cfg.RPCServer == "" {
		cfg.RPCServer = defaultRPCServer(cfg.Network)
	}
	if cfg.PageSize < 0 {
		return nil, errors.New("--page-size must be >= 0")
	}
	if cfg.PreviewShardSpan <= 0 {
		return nil, errors.New("--preview-shard-span must be > 0")
	}
	if cfg.ReapStartHeight < -1 {
		return nil, errors.New("--reap-start-height must be >= 0 or -1")
	}
	return cfg, nil
}

func runWithOutput(cfg *config, out io.Writer) error {
	params, err := resolveParams(cfg.Network)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.OutDir, 0700); err != nil {
		return err
	}

	if cfg.InputPath != "" {
		return generatePreview(cfg, params, cfg.InputPath, nil, out)
	}

	var utxoPath string
	var manifest *exportManifest
	switch cfg.Source {
	case "rpc":
		utxoPath, manifest, err = exportOnline(cfg, chaincfg.GetExpiryParams(params).WindowBlocks)
	case "btcd-db":
		utxoPath, manifest, err = exportBTCDDB(cfg, params)
	default:
		err = fmt.Errorf("unsupported --source %q", cfg.Source)
	}
	if err != nil {
		return err
	}
	manifestPath := manifestPathFor(cfg.OutDir, manifest.SnapshotHeight, manifest.SnapshotHash)
	_, reportErr := fmt.Fprintf(out, "utxo_snapshot=%s\nmanifest=%s\n", utxoPath, manifestPath)
	if reportErr != nil {
		reportErr = fmt.Errorf("report snapshot paths: %w", reportErr)
	}
	if !manifest.SnapshotStable && !cfg.AllowMovingTip {
		return errors.Join(movedTipError(manifest), reportErr)
	}
	if cfg.NoPreview {
		return reportErr
	}
	// A reporting failure must not discard a completed snapshot or
	// silently skip the requested preview.
	return errors.Join(reportErr, generatePreview(cfg, params, utxoPath, manifest, out))
}

func movedTipError(m *exportManifest) error {
	if m.FirstChangedPage != 0 {
		return fmt.Errorf("chain tip changed during export on listexpiring page %d", m.FirstChangedPage)
	}
	return fmt.Errorf("chain tip changed during export: started %d/%s ended %d/%s",
		m.SnapshotHeight, m.SnapshotHash, m.FinalHeight, m.FinalHash)
}

func exportOnline(cfg *config, window uint64) (string, *exportManifest, error) {
	client, err := rpcClient(cfg)
	if err != nil {
		return "", nil, err
	}
	defer client.Shutdown()

	startedAt := time.Now().UTC()
	chainInfo, err := client.GetBlockChainInfo()
	if err != nil {
		return "", nil, fmt.Errorf("getblockchaininfo: %w", err)
	}
	if err := checkExportTip(chainInfo, cfg.Network); err != nil {
		return "", nil, err
	}
	stats, err := client.GetExpiryIndexStats()
	if err != nil {
		return "", nil, fmt.Errorf("getexpiryindexstats: %w", err)
	}
	if stats.Disabled {
		return "", nil, errors.New("expiry index is disabled")
	}
	if stats.TotalUTXOs < 0 {
		return "", nil, errors.New("negative expiry index count")
	}
	if stats.TipHeight != chainInfo.Blocks {
		return "", nil, fmt.Errorf("expiry index tip %d does not match chain height %d", stats.TipHeight, chainInfo.Blocks)
	}
	if stats.TipHash != "" && stats.TipHash != chainInfo.BestBlockHash {
		return "", nil, fmt.Errorf("expiry index block %s differs from chain tip %s at height %d",
			stats.TipHash, chainInfo.BestBlockHash, chainInfo.Blocks)
	}

	if p := stats.NetworkParams; p != nil && p.WindowBlocks != 0 && p.WindowBlocks != window {
		return "", nil, fmt.Errorf("RPC expiry window %d differs from %s window %d",
			p.WindowBlocks, cfg.Network, window)
	}

	pageSize := cfg.PageSize
	if pageSize == 0 {
		pageSize = 10000
		if stats.NetworkParams != nil && stats.NetworkParams.ListBatchLimit > 0 {
			pageSize = stats.NetworkParams.ListBatchLimit
		}
	}

	endHeight, err := resolveEndHeight(cfg, chainInfo, stats)
	if err != nil {
		return "", nil, err
	}

	utxoPath := utxoPathFor(cfg.OutDir, chainInfo.Blocks, chainInfo.BestBlockHash)
	writer, err := newJSONLGzipWriter(utxoPath)
	if err != nil {
		return "", nil, err
	}

	defer writer.Abort()

	// Full-index counts apply only when the scan covers every possible
	// expiry. An explicit range is also allowed on older nodes that do
	// not report a window.
	partial := stats.NetworkParams == nil || cfg.partialRange(chainInfo.Blocks, endHeight, stats.NetworkParams.WindowBlocks)
	manifest := &exportManifest{
		PartialRange:         partial,
		Network:              cfg.Network,
		Source:               "rpc-expiryindex",
		SnapshotHeight:       chainInfo.Blocks,
		SnapshotHash:         chainInfo.BestBlockHash,
		StatsTotalUTXOs:      stats.TotalUTXOs,
		StatsTotalExpiryKeys: stats.TotalExpiryKeys,
		StartHeight:          int32(cfg.StartHeight),
		EndHeight:            int32(endHeight),
		PageSize:             pageSize,
		ExportStartedAt:      startedAt,
		OutputFile:           utxoPath,
	}

	if err := scanExpiryPages(client, manifest, writer, window); err != nil {
		return "", nil, err
	}

	finalInfo, err := client.GetBlockChainInfo()
	if err != nil {
		return "", nil, fmt.Errorf("final getblockchaininfo: %w", err)
	}
	if err := checkExportTip(finalInfo, cfg.Network); err != nil {
		return "", nil, err
	}
	manifest.FinalHeight = finalInfo.Blocks
	manifest.FinalHash = finalInfo.BestBlockHash
	manifest.SnapshotStable = manifest.FirstChangedPage == 0 && finalInfo.Blocks == chainInfo.Blocks &&
		finalInfo.BestBlockHash == chainInfo.BestBlockHash
	if err := validateManifest(manifest); err != nil {
		return "", nil, err
	}
	// A diagnostic from a rejected run may be useful in an empty
	// directory. Never replace a previous export with that sample.
	if !manifest.SnapshotStable && !cfg.AllowMovingTip {
		report := manifestPathFor(cfg.OutDir, manifest.SnapshotHeight, manifest.SnapshotHash)
		for _, path := range []string{utxoPath, report} {
			if _, err := os.Lstat(path); err == nil {
				return "", nil, fmt.Errorf("%w (kept previous export)", movedTipError(manifest))
			} else if !os.IsNotExist(err) {
				return "", nil, err
			}
		}
	}
	if err := writer.publishSnapshot(cfg, manifest); err != nil {
		return "", nil, err
	}

	return utxoPath, manifest, nil
}

func updateManifestForRow(manifest *exportManifest, previous *utxoRow, row utxoRow, amountKnown bool) error {
	if row.AmountSat < 0 || row.AmountSat > math.MaxInt64-manifest.SumAmountSat {
		return fmt.Errorf("invalid amount or overflowing total at export row %d", manifest.RowCount+1)
	}
	manifest.RowCount++
	manifest.SumAmountSat += row.AmountSat
	if !amountKnown {
		manifest.MissingAmountCount++
	}
	if manifest.RowCount == 1 || row.ExpiryHeight < manifest.FirstExpiryHeight {
		manifest.FirstExpiryHeight = row.ExpiryHeight
	}
	if row.ExpiryHeight > manifest.LastExpiryHeight {
		manifest.LastExpiryHeight = row.ExpiryHeight
	}
	if previous == nil {
		return nil
	}
	cmp := compareUTXORowsExportOrder(*previous, row)
	if cmp == 0 {
		manifest.DuplicateOutpointCount++
	}
	if cmp > 0 {
		manifest.OrderViolationCount++
	}
	return nil
}

func resolveEndHeight(cfg *config, chainInfo *btcjson.GetBlockChainInfoResult,
	stats *btcjson.ExpiryIndexStatsResult) (int, error) {
	var window uint64
	if stats.NetworkParams != nil {
		window = stats.NetworkParams.WindowBlocks
	}
	return cfg.scanEnd(chainInfo.Blocks, window)
}

func (cfg *config) validateRange() error {
	if cfg.StartHeight < 0 || cfg.StartHeight > math.MaxInt32 {
		return errors.New("--start-height is outside the chain height range")
	}
	if cfg.EndHeight < -1 || cfg.EndHeight > math.MaxInt32 {
		return errors.New("--end-height is outside the chain height range")
	}
	if cfg.EndHeightSet && cfg.EndHeight < cfg.StartHeight {
		return fmt.Errorf("end height %d is below start height %d", cfg.EndHeight, cfg.StartHeight)
	}
	return nil
}

// Both the RPC cursor and the export manifest use signed 32-bit heights.
func (cfg *config) scanEnd(tip int32, window uint64) (int, error) {
	if err := cfg.validateRange(); err != nil {
		return 0, err
	}
	if tip < 0 {
		return 0, fmt.Errorf("negative snapshot height %d", tip)
	}
	if cfg.EndHeightSet {
		return cfg.EndHeight, nil
	}
	if window == 0 {
		return 0, errors.New("--end-height is required when expiry network params are unavailable")
	}
	if window > uint64(math.MaxInt32-tip) {
		return 0, errors.New("computed end height exceeds the chain height range")
	}
	end := int(tip) + int(window)
	if end < cfg.StartHeight {
		return 0, fmt.Errorf("end height %d is below start height %d", end, cfg.StartHeight)
	}
	return end, nil
}

func rpcClient(cfg *config) (*rpcclient.Client, error) {
	connCfg := &rpcclient.ConnConfig{
		Host:         cfg.RPCServer,
		User:         cfg.RPCUser,
		Pass:         cfg.RPCPass,
		HTTPPostMode: true,
		DisableTLS:   cfg.NoTLS,
	}
	if cfg.RPCCert != "" {
		cert, err := os.ReadFile(filepath.Clean(cfg.RPCCert))
		if err != nil {
			return nil, fmt.Errorf("read RPC cert: %w", err)
		}
		connCfg.DisableTLS = false
		connCfg.Certificates = cert
	}
	return rpcclient.New(connCfg, nil)
}

func (cfg *config) partialRange(tip int32, end int, window uint64) bool {
	return cfg.StartHeight != 0 || window == 0 || end < int(tip) || uint64(end-int(tip)) < window
}

func validateManifest(manifest *exportManifest) error {
	var problems []string
	if manifest.SnapshotStable && !manifest.PartialRange && manifest.StatsTotalUTXOs >= 0 &&
		manifest.RowCount != int64(manifest.StatsTotalUTXOs) {
		problems = append(problems, fmt.Sprintf("row_count=%d stats_total_utxos=%d",
			manifest.RowCount, manifest.StatsTotalUTXOs))
	}
	if manifest.Source == "rpc-expiryindex" && manifest.SnapshotStable && !manifest.PartialRange &&
		manifest.ScannedExpiryKeys != int64(manifest.StatsTotalExpiryKeys) {
		problems = append(problems, fmt.Sprintf("scanned_expiry_keys=%d stats_total_expiry_keys=%d",
			manifest.ScannedExpiryKeys, manifest.StatsTotalExpiryKeys))
	}
	if manifest.DuplicateOutpointCount != 0 {
		problems = append(problems, fmt.Sprintf("duplicate_outpoint_count=%d", manifest.DuplicateOutpointCount))
	}
	if manifest.OrderViolationCount != 0 {
		problems = append(problems, fmt.Sprintf("order_violation_count=%d", manifest.OrderViolationCount))
	}
	if manifest.MissingAmountCount != 0 {
		problems = append(problems, fmt.Sprintf("missing_amount_count=%d", manifest.MissingAmountCount))
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("export integrity check failed: %s", strings.Join(problems, "; "))
}

func utxoPathFor(outDir string, height int32, hash string) string {
	return filepath.Join(outDir, fmt.Sprintf("utxo-expiry-snapshot-%d-%s.jsonl.gz", height, cleanHash(hash)))
}

func manifestPathFor(outDir string, height int32, hash string) string {
	return filepath.Join(outDir, fmt.Sprintf("utxo-expiry-snapshot-%d-%s.manifest.json", height, cleanHash(hash)))
}

func previewPaths(outDir string, height int32, hash string) (string, string) {
	clean := cleanHash(hash)
	return filepath.Join(outDir, fmt.Sprintf("reap-preview-detail-%d-%s.jsonl.gz", height, clean)),
		filepath.Join(outDir, fmt.Sprintf("reap-preview-summary-%d-%s.json", height, clean))
}

func aggregatePreviewPaths(outDir string, height int32, hash string) (string, string) {
	clean := cleanHash(hash)
	return filepath.Join(outDir, fmt.Sprintf("reap-preview-blocks-%d-%s.jsonl.gz", height, clean)),
		filepath.Join(outDir, fmt.Sprintf("reap-preview-aggregate-summary-%d-%s.json", height, clean))
}

func aggregateWorkDir(cfg *config) string {
	if cfg.PreviewWorkDir != "" {
		return cfg.PreviewWorkDir
	}
	return cfg.OutDir
}

func reapStartHeight(cfg *config, params *chaincfg.Params) uint64 {
	if cfg.ReapStartHeight >= 0 {
		return uint64(cfg.ReapStartHeight)
	}
	if cfg.ForkHeight >= 0 {
		// Keep the network's interval when rehearsing a different anchor.
		expiry := chaincfg.GetExpiryParams(params)
		delay := expiry.ReapConsensusAtHeight - chaincfg.GetOBTCForkHeight(params)
		return uint64(cfg.ForkHeight) + uint64(delay)
	}
	return 0
}

func cleanHash(hash string) string {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return "unknown"
	}
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, hash)
}

func defaultRPCServer(network string) string {
	switch strings.ToLower(network) {
	case "obtcmainnet", "obtc-mainnet":
		return "127.0.0.1:9528"
	case "obtcmainnet72h", "obtc-mainnet-72h":
		return "127.0.0.1:39528"
	case "obtctestnet", "obtc-testnet":
		return "127.0.0.1:19528"
	case "obtcregtest", "obtc-regtest":
		return "127.0.0.1:29528"
	default:
		return "127.0.0.1:9528"
	}
}

func resolveParams(network string) (*chaincfg.Params, error) {
	switch strings.ToLower(strings.TrimSpace(network)) {
	case "obtcmainnet", "obtc-mainnet":
		return &chaincfg.ObtcMainNetParams, nil
	case "obtcmainnet72h", "obtc-mainnet-72h":
		return &chaincfg.ObtcMainNet72hParams, nil
	case "obtctestnet", "obtc-testnet":
		return &chaincfg.ObtcTestNetParams, nil
	case "obtcregtest", "obtc-regtest":
		return &chaincfg.ObtcRegTestParams, nil
	default:
		return nil, fmt.Errorf("unsupported network %q", network)
	}
}
