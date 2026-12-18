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
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/cmd/internal/rehearsal"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/wire"
)

type config struct {
	Network     string
	DBType      string
	DBPath      string
	DBNet       string
	ForkHeight  int
	ForkHash    string
	Blocks      int
	BTCNextBits uint
	OutPath     string
}

type result struct {
	ForkHeight               int32     `json:"fork_height"`
	ForkHash                 string    `json:"fork_hash"`
	AnchorBits               uint32    `json:"anchor_bits"`
	AnchorTime               time.Time `json:"anchor_time"`
	FirstOBTCHeight          int32     `json:"first_obtc_height"`
	FirstOBTCBits            uint32    `json:"first_obtc_bits"`
	BTCNextBitsChecked       uint32    `json:"btc_next_bits_checked"`
	BTCNextRejected          bool      `json:"btc_next_rejected"`
	BTCNextRejectError       string    `json:"btc_next_reject_error,omitempty"`
	SimulatedBlocks          int       `json:"simulated_blocks"`
	SimulationTipHeight      int32     `json:"simulation_tip_height"`
	SimulationTipBits        uint32    `json:"simulation_tip_bits"`
	ForkDAABootstrapEnd      int32     `json:"fork_daa_bootstrap_end"`
	ForkDAABootstrapHalfLife string    `json:"fork_daa_bootstrap_half_life"`
	ForkDAANormalHalfLife    string    `json:"fork_daa_normal_half_life"`
	GeneratedAt              time.Time `json:"generated_at"`
}

type rehearsalChain struct {
	params *chaincfg.Params
}

func (c rehearsalChain) ChainParams() *chaincfg.Params {
	return c.params
}

func (c rehearsalChain) BlocksPerRetarget() int32 {
	return int32(c.params.TargetTimespan / c.params.TargetTimePerBlock)
}

func (c rehearsalChain) MinRetargetTimespan() int64 {
	targetTimespan := int64(c.params.TargetTimespan / time.Second)
	return targetTimespan / c.params.RetargetAdjustmentFactor
}

func (c rehearsalChain) MaxRetargetTimespan() int64 {
	targetTimespan := int64(c.params.TargetTimespan / time.Second)
	return targetTimespan * c.params.RetargetAdjustmentFactor
}

func (c rehearsalChain) VerifyCheckpoint(height int32, hash *chainhash.Hash) bool {
	return true
}

func (c rehearsalChain) FindPreviousCheckpoint() (blockchain.HeaderCtx, error) {
	return nil, nil
}

// Simulated headers have fixed spacing. Keep their actual difficulty bits
// in height order so both ASERT anchors are available in constant time.
type rehearsalNode struct {
	height    int32
	timestamp int64
	spacing   int64
	bits      []uint32
}

func (n *rehearsalNode) Height() int32                { return n.height }
func (n *rehearsalNode) Bits() uint32                 { return n.bits[len(n.bits)-1] }
func (n *rehearsalNode) Timestamp() int64             { return n.timestamp }
func (n *rehearsalNode) Parent() blockchain.HeaderCtx { return n.RelativeAncestorCtx(1) }

func (n *rehearsalNode) RelativeAncestorCtx(distance int32) blockchain.HeaderCtx {
	if n == nil || distance < 0 || int(distance) >= len(n.bits) {
		return nil
	}
	if distance == 0 {
		return n
	}
	return &rehearsalNode{
		height:    n.height - distance,
		timestamp: n.timestamp - int64(distance)*n.spacing,
		spacing:   n.spacing,
		bits:      n.bits[:len(n.bits)-int(distance)],
	}
}

func main() {
	os.Exit(command(os.Args[1:], os.Stdout, os.Stderr))
}

func command(args []string, stdout, stderr io.Writer) int {
	cfg, err := parseConfig(args)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "configuration error: %v\n", err)
		return 2
	}
	res, err := run(cfg)
	if err == nil {
		err = rehearsal.Publish(cfg.OutPath, res, stdout)
	}
	if err != nil {
		fmt.Fprintf(stderr, "obtc-fork-rehearsal: %v\n", err)
		return 1
	}
	return 0
}

func parseConfig(args []string) (*config, error) {
	cfg := &config{
		Network:    "obtcmainnet72h",
		DBType:     "ffldb",
		DBNet:      "mainnet",
		ForkHeight: -1,
		Blocks:     32,
	}
	fs := flag.NewFlagSet("obtc-fork-rehearsal", flag.ContinueOnError)
	fs.StringVar(&cfg.Network, "network", cfg.Network, "consensus network: obtcmainnet72h|obtcmainnet")
	fs.StringVar(&cfg.DBType, "dbtype", cfg.DBType, "database backend")
	fs.StringVar(&cfg.DBPath, "dbpath", "", "path to blocks database directory")
	fs.StringVar(&cfg.DBNet, "dbnet", cfg.DBNet, "database network: mainnet|testnet3|testnet4|regtest|simnet")
	fs.IntVar(&cfg.ForkHeight, "fork-height", cfg.ForkHeight, "BTC fork anchor height")
	fs.StringVar(&cfg.ForkHash, "fork-hash", "", "BTC fork anchor hash")
	fs.IntVar(&cfg.Blocks, "blocks", cfg.Blocks, "number of post-fork OBTC headers to simulate")
	fs.UintVar(&cfg.BTCNextBits, "btc-next-bits", 0, "optional BTC H+1 bits to verify rejection; defaults to anchor bits")
	fs.StringVar(&cfg.OutPath, "out", "", "optional JSON result path")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() != 0 {
		return nil, errors.New("unexpected positional arguments")
	}
	if cfg.DBPath == "" {
		return nil, errors.New("--dbpath is required")
	}
	if strings.TrimSpace(cfg.ForkHash) == "" {
		return nil, errors.New("--fork-hash is required")
	}
	if _, err := cfg.params(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (cfg *config) params() (*chaincfg.Params, error) {
	if cfg.ForkHeight < 0 || cfg.ForkHeight > math.MaxInt32 {
		return nil, errors.New("--fork-height must be a nonnegative chain height")
	}
	if cfg.Blocks < 1 || cfg.Blocks > math.MaxInt32-cfg.ForkHeight {
		return nil, errors.New("--blocks must be positive and keep the simulation tip in range")
	}
	if cfg.BTCNextBits > math.MaxUint32 {
		return nil, errors.New("--btc-next-bits exceeds uint32")
	}
	return rehearsalParams(cfg.Network, int32(cfg.ForkHeight))
}

func run(cfg *config) (*result, error) {
	params, err := cfg.params()
	if err != nil {
		return nil, err
	}
	if err := rehearsal.ValidateStorage(cfg.DBPath, "", cfg.OutPath); err != nil {
		return nil, err
	}
	header, err := readAnchor(cfg)
	if err != nil {
		return nil, err
	}
	return simulate(cfg, params, header)
}

func readAnchor(cfg *config) (header *wire.BlockHeader, err error) {
	dbNet, err := rehearsal.DBNet(cfg.DBNet)
	if err != nil {
		return nil, err
	}
	db, err := database.Open(cfg.DBType, filepath.Clean(cfg.DBPath), dbNet)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			header = nil
			err = errors.Join(err, fmt.Errorf("close source db: %w", closeErr))
		}
	}()

	expectedHash, err := chainhash.NewHashFromStr(strings.TrimSpace(cfg.ForkHash))
	if err != nil {
		return nil, fmt.Errorf("parse fork hash: %w", err)
	}
	actualHash, err := blockchain.HashByHeightFromDB(db, int32(cfg.ForkHeight))
	if err != nil {
		return nil, fmt.Errorf("read fork anchor hash: %w", err)
	}
	if !actualHash.IsEqual(expectedHash) {
		return nil, fmt.Errorf("fork anchor mismatch at height %d: local=%s expected=%s",
			cfg.ForkHeight, actualHash, expectedHash)
	}
	anchorHeader, err := blockchain.HeaderByHeightFromDB(db, int32(cfg.ForkHeight))
	if err != nil {
		return nil, fmt.Errorf("read fork anchor header: %w", err)
	}

	if anchorHeader.BlockHash() != *actualHash {
		return nil, errors.New("anchor header does not match the height index")
	}
	return anchorHeader, nil
}

func simulate(cfg *config, params *chaincfg.Params, anchorHeader *wire.BlockHeader) (*result, error) {
	// Header timestamps serialize as unsigned seconds. Check the entire
	// interval before allocating history or doing any difficulty work.
	spacing := int64(params.TargetTimePerBlock / time.Second)
	stamp := anchorHeader.Timestamp.Unix()
	if cfg.Blocks < 1 || stamp < 0 || stamp > math.MaxUint32 || spacing <= 0 ||
		int64(cfg.Blocks) > (math.MaxUint32-stamp)/spacing {
		return nil, errors.New("simulation exceeds the block header timestamp range")
	}

	chain := rehearsalChain{params: params}
	history := make([]uint32, 1, cfg.Blocks+1)
	history[0] = anchorHeader.Bits
	anchor := &rehearsalNode{
		height:    int32(cfg.ForkHeight),
		timestamp: stamp,
		spacing:   spacing,
		bits:      history,
	}
	btcNextBits := uint32(cfg.BTCNextBits)
	if btcNextBits == 0 {
		btcNextBits = anchorHeader.Bits
	}

	last := anchor
	var firstBits uint32
	var rejectErr error
	for i := 1; i <= cfg.Blocks; i++ {
		nextTime := time.Unix(last.timestamp+spacing, 0).UTC()
		bits, err := blockchain.CalcNextRequiredDifficultyForHeader(last, nextTime, chain)
		if err != nil {
			return nil, fmt.Errorf("calculate difficulty at height %d: %w", last.height+1, err)
		}
		header := &wire.BlockHeader{Version: 4, Bits: bits, Timestamp: nextTime}
		if err := blockchain.CheckBlockHeaderContext(header, last, blockchain.BFNone, chain, true); err != nil {
			return nil, fmt.Errorf("validate OBTC header at height %d: %w", last.height+1, err)
		}
		if i == 1 {
			firstBits = bits
			if bits != params.ForkDAAForkResetBits {
				return nil, fmt.Errorf("H+1 bits %08x differ from fork reset %08x", bits, params.ForkDAAForkResetBits)
			}
			// Keep the control header identical except for its difficulty.
			control := *header
			control.Bits = btcNextBits
			rejectErr = blockchain.CheckBlockHeaderContext(&control, anchor, blockchain.BFNone, chain, true)
			var rule blockchain.RuleError
			if rejectErr == nil {
				return nil, fmt.Errorf("BTC H+1 bits %08x were not rejected by fork DAA", btcNextBits)
			}
			if !errors.As(rejectErr, &rule) || rule.ErrorCode != blockchain.ErrUnexpectedDifficulty {
				return nil, fmt.Errorf("unexpected BTC H+1 rejection: %w", rejectErr)
			}
		}
		last = &rehearsalNode{
			height:    last.height + 1,
			timestamp: nextTime.Unix(),
			spacing:   spacing,
			bits:      append(last.bits, bits),
		}
	}
	return &result{
		ForkHeight:               int32(cfg.ForkHeight),
		ForkHash:                 anchorHeader.BlockHash().String(),
		AnchorBits:               anchorHeader.Bits,
		AnchorTime:               anchorHeader.Timestamp,
		FirstOBTCHeight:          int32(cfg.ForkHeight) + 1,
		FirstOBTCBits:            firstBits,
		BTCNextBitsChecked:       btcNextBits,
		BTCNextRejected:          true,
		BTCNextRejectError:       rejectErr.Error(),
		SimulatedBlocks:          cfg.Blocks,
		SimulationTipHeight:      last.height,
		SimulationTipBits:        last.Bits(),
		ForkDAABootstrapEnd:      params.ForkDAABootstrapEndHeight,
		ForkDAABootstrapHalfLife: params.ForkDAABootstrapHalfLife.String(),
		ForkDAANormalHalfLife:    params.ForkDAANormalHalfLife.String(),
		GeneratedAt:              time.Now().UTC(),
	}, nil
}

func rehearsalParams(network string, forkHeight int32) (*chaincfg.Params, error) {
	const bootstrapBlocks = chaincfg.ObtcMainNetActivationHeight - chaincfg.ObtcMainNetForkHeight
	if forkHeight < 0 || forkHeight > math.MaxInt32-bootstrapBlocks {
		return nil, errors.New("fork bootstrap interval is outside the chain height range")
	}
	if strings.EqualFold(strings.TrimSpace(network), "obtcmainnet72h") {
		if forkHeight != chaincfg.ObtcMainNet72hForkHeight {
			return nil, fmt.Errorf("obtcmainnet72h fork height got %d want %d",
				forkHeight, chaincfg.ObtcMainNet72hForkHeight)
		}
		params := chaincfg.ObtcMainNet72hParams
		params.PowLimit = new(big.Int).Set(chaincfg.ObtcMainNet72hParams.PowLimit)
		return &params, nil
	}
	if !strings.EqualFold(strings.TrimSpace(network), "obtcmainnet") {
		return nil, fmt.Errorf("unsupported consensus network %q", network)
	}

	params := chaincfg.ObtcMainNetParams
	params.PowLimit = new(big.Int).Set(chaincfg.ObtcMainNetParams.PowLimit)
	params.ForkDAAStartHeight = forkHeight + 1
	params.ForkDAABootstrapEndHeight = forkHeight + bootstrapBlocks
	return &params, nil
}
