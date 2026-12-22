// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/btcsuite/btcd/wire"
)

const (
	defaultPrepareValue      = int64(300_000)
	defaultSpamValue         = int64(120_000)
	defaultFeeRate           = int64(10)
	defaultFanoutSize        = 200
	defaultConsolidateInputs = 6
)

type cliConfig struct {
	rpcServer       string
	rpcUser         string
	rpcPass         string
	mirrorRPCServer string
	mirrorRPCUser   string
	mirrorRPCPass   string
	network         string
	stateFile       string
	seedTag         string
}

type simulator struct {
	client       *rpcclient.Client
	mirrorClient *rpcclient.Client
	net          *chaincfg.Params
	wallet       *wallet
	ownsClient   bool
	unlockState  func()
}

type spamStats struct {
	Attempted        int
	Accepted         int
	Rejected         int
	Mode             string
	LastRejectReason string
}

type spamRandomizer struct {
	valueMin        btcutil.Amount
	valueMax        btcutil.Amount
	randomizeValue  bool
	randomizeInputs bool
	seed            int64
	rng             *rand.Rand
}

func main() {
	if err := run(os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintf(os.Stderr, "devnetsim: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		printUsage()
		return fmt.Errorf("missing command")
	}

	switch args[0] {
	case "miningaddr":
		return runMiningAddr(args[1:])
	case "status":
		return runStatus(args[1:])
	case "newaddr":
		return runNewAddr(args[1:])
	case "prepare":
		return runPrepare(args[1:])
	case "spam":
		return runSpam(args[1:])
	case "help", "-h", "--help":
		printUsage()
		return nil
	default:
		printUsage()
		return fmt.Errorf("unknown command %q", args[0])
	}
}

// flag stops at the first positional argument. Do not silently drop the
// remaining options and continue with a default network or state file.
func parseCommandFlags(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("%s: unexpected positional arguments", fs.Name())
	}
	return nil
}

func defaultStateFile() string {
	return filepath.Join(".", "devnet-data", "devnetsim", "state.json")
}

func resolveNetwork(name string) (*chaincfg.Params, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "simnet":
		return &chaincfg.SimNetParams, nil
	case "obtcregtest", "obtc-regtest":
		return &chaincfg.ObtcRegTestParams, nil
	case "obtctestnet", "obtc-testnet":
		return &chaincfg.ObtcTestNetParams, nil
	default:
		return nil, fmt.Errorf("unsupported network %q", name)
	}
}

func addCommonFlags(fs *flag.FlagSet, cfg *cliConfig, includeRPC bool) {
	if includeRPC {
		fs.StringVar(&cfg.rpcServer, "rpcserver", "127.0.0.1:18556", "RPC server")
		fs.StringVar(&cfg.rpcUser, "rpcuser", "obtc", "RPC username")
		fs.StringVar(&cfg.rpcPass, "rpcpass", "obtcpass", "RPC password")
		fs.StringVar(&cfg.mirrorRPCServer, "mirror-rpcserver", "", "optional secondary RPC server for mirrored broadcast")
		fs.StringVar(&cfg.mirrorRPCUser, "mirror-rpcuser", "obtc", "secondary RPC username")
		fs.StringVar(&cfg.mirrorRPCPass, "mirror-rpcpass", "obtcpass", "secondary RPC password")
	}
	fs.StringVar(&cfg.network, "network", "simnet", "network: simnet|obtcregtest|obtctestnet")
	fs.StringVar(&cfg.stateFile, "statefile", defaultStateFile(), "wallet state file")
	fs.StringVar(&cfg.seedTag, "seed-tag", "primary", "deterministic wallet namespace")
}

func newSimulator(cfg cliConfig) (*simulator, error) {
	net, err := resolveNetwork(cfg.network)
	if err != nil {
		return nil, err
	}

	connCfg := &rpcclient.ConnConfig{
		Host:         cfg.rpcServer,
		Params:       net.Name,
		User:         cfg.rpcUser,
		Pass:         cfg.rpcPass,
		DisableTLS:   true,
		HTTPPostMode: true,
	}

	client, err := rpcclient.New(connCfg, nil)
	if err != nil {
		return nil, fmt.Errorf("connect rpc: %w", err)
	}

	sim, err := newSimulatorWithClient(client, cfg.stateFile, cfg.seedTag, net, true)
	if err != nil {
		client.Shutdown()
		client.WaitForShutdown()
		return nil, err
	}

	if cfg.mirrorRPCServer != "" {
		mirrorCfg := &rpcclient.ConnConfig{
			Host:         cfg.mirrorRPCServer,
			Params:       net.Name,
			User:         cfg.mirrorRPCUser,
			Pass:         cfg.mirrorRPCPass,
			DisableTLS:   true,
			HTTPPostMode: true,
		}
		mirrorClient, err := rpcclient.New(mirrorCfg, nil)
		if err != nil {
			sim.close()
			return nil, fmt.Errorf("connect mirror rpc: %w", err)
		}
		sim.mirrorClient = mirrorClient
	}

	return sim, nil
}

func newUpdatingSimulator(cfg cliConfig) (*simulator, error) {
	if _, err := resolveNetwork(cfg.network); err != nil {
		return nil, err
	}
	release, err := lockStateFile(cfg.stateFile, 0)
	if err != nil {
		return nil, err
	}
	sim, err := newSimulator(cfg)
	if err != nil {
		release()
		return nil, err
	}
	sim.unlockState = release
	return sim, nil
}

func newSimulatorWithClient(client *rpcclient.Client, stateFile, seedTag string,
	net *chaincfg.Params, ownsClient bool) (*simulator, error) {

	km, err := loadKeyManager(stateFile, net, seedTag)
	if err != nil {
		return nil, err
	}

	return &simulator{
		client:     client,
		net:        net,
		wallet:     newWallet(km),
		ownsClient: ownsClient,
	}, nil
}

func (s *simulator) close() {
	if s.mirrorClient != nil {
		s.mirrorClient.Shutdown()
		s.mirrorClient.WaitForShutdown()
	}
	if s.client != nil && s.ownsClient {
		s.client.Shutdown()
		s.client.WaitForShutdown()
	}
	if s.unlockState != nil {
		s.unlockState()
		s.unlockState = nil
	}
}

var errWalletTipChanged = errors.New("chain tip changed during wallet sync")

func (s *simulator) syncWallet(target *wallet) error {
	_, err := s.syncSnapshot(target)
	return err
}

// syncSnapshot publishes a complete wallet and its matching mempool count.
// All scans use fresh maps, preserving the previous state on any failure.
func (s *simulator) syncSnapshot(target *wallet) (int, error) {
	network, err := s.client.GetCurrentNet()
	if err != nil {
		return 0, fmt.Errorf("get current network: %w", err)
	}
	if network != target.km.net.Net {
		return 0, fmt.Errorf("RPC network %s does not match wallet network %s",
			network, target.km.net.Name)
	}

	view := *target
	view.clearPending()
	var previous *chainhash.Hash
	// Catch up a growing chain without rereading its prefix. Limit the
	// number of passes so a moving tip cannot keep status blocked forever.
	for range 3 {
		if previous == nil {
			view.resetConfirmed(0)
			previous = view.km.net.GenesisHash
		}
		tip, height, err := s.client.GetBestBlock()
		if err != nil {
			return 0, fmt.Errorf("get best block: %w", err)
		}
		err = s.extendSnapshot(&view, *previous, *tip, height)
		if errors.Is(err, errWalletTipChanged) {
			previous = nil
			continue
		}
		if err != nil {
			return 0, err
		}

		// Pin the mempool list between two observations of the same tip.
		// Fetching each transaction by ID preserves this snapshot even if
		// the live mempool changes while the transactions are retrieved.
		ids, err := s.client.GetRawMempool()
		if err != nil {
			return 0, fmt.Errorf("get raw mempool: %w", err)
		}
		finalTip, finalHeight, err := s.client.GetBestBlock()
		if err != nil {
			return 0, fmt.Errorf("recheck best block: %w", err)
		}
		if finalHeight > height {
			previous = tip
			continue
		}
		if *finalTip != *tip || finalHeight != height {
			previous = nil
			continue
		}
		for _, id := range ids {
			tx, err := s.client.GetRawTransaction(id)
			if err != nil {
				return 0, fmt.Errorf("get raw transaction %s: %w", id, err)
			}
			if *tx.Hash() != *id {
				return 0, fmt.Errorf("mempool transaction hash mismatch for %s", id)
			}
			view.applyBroadcast(tx.MsgTx())
		}
		*target = view
		return len(ids), nil
	}
	return 0, errWalletTipChanged
}

// extendSnapshot checks every parent link so a reorg during the scan
// cannot splice two branches together. Genesis outputs are not spendable.
func (s *simulator) extendSnapshot(view *wallet, previous, tip chainhash.Hash, height int32) error {
	if height < 0 {
		return fmt.Errorf("invalid best height %d", height)
	}
	if height < view.currentHeight {
		return errWalletTipChanged
	}
	for h := int64(view.currentHeight) + 1; h <= int64(height); h++ {
		hash, err := s.client.GetBlockHash(h)
		if err != nil {
			return fmt.Errorf("get block hash at %d: %w", h, err)
		}
		block, err := s.client.GetBlock(hash)
		if err != nil {
			return fmt.Errorf("get block %s: %w", hash, err)
		}
		if block.BlockHash() != *hash {
			return fmt.Errorf("block hash mismatch at height %d", h)
		}
		if block.Header.PrevBlock != previous {
			return errWalletTipChanged
		}
		for _, tx := range block.Transactions {
			if err := view.addConfirmedFromBlock(tx, int32(h)); err != nil {
				return err
			}
		}
		previous = *hash
	}
	if previous != tip {
		return errWalletTipChanged
	}
	view.currentHeight = height
	return nil
}

func (s *simulator) syncChain() error {
	return s.syncWallet(s.wallet)
}

// Summary output only needs the count. Wallet snapshots still read
// individual transaction IDs to apply unconfirmed changes.
func (s *simulator) mempoolCount() (int64, error) {
	info, err := s.client.GetMempoolInfo()
	if err != nil {
		return 0, fmt.Errorf("get mempool info: %w", err)
	}
	return info.Size, nil
}

func (s *simulator) mineBlocks(num uint32) ([]*chainhash.Hash, error) {
	if num == 0 {
		return nil, nil
	}

	isGenerating, err := s.client.GetGenerate()
	if err != nil {
		return nil, fmt.Errorf("check continuous miner: %w", err)
	}
	if isGenerating {
		if err := s.client.SetGenerate(false, -1); err != nil {
			return nil, fmt.Errorf("stop continuous miner: %w", err)
		}
	}

	hashes, err := s.client.Generate(num)
	if err != nil {
		return nil, err
	}

	if uint64(len(hashes)) != uint64(num) {
		return nil, fmt.Errorf("generate returned %d block hashes, expected %d", len(hashes), num)
	}
	s.wallet.clearPending()
	return hashes, nil
}

// ensureSpendableBalance starts from the caller's synchronized wallet.
// A node may mine successfully while paying a different wallet. Do not
// generate indefinitely when no funds mature over a full maturity window.
func (s *simulator) ensureSpendableBalance(required btcutil.Amount) error {
	bestBalance, bestHeight := s.wallet.spendableBalance(), s.wallet.currentHeight
	maturity := int32(s.net.CoinbaseMaturity)
	for bestBalance < required {
		before := s.wallet.currentHeight
		blocks := uint32(25)
		if before < maturity {
			blocks = uint32(maturity) + 1
		}
		if _, err := s.mineBlocks(blocks); err != nil {
			return fmt.Errorf("mine funding blocks: %w", err)
		}
		if err := s.syncChain(); err != nil {
			return err
		}

		height := s.wallet.currentHeight
		if height <= before {
			return fmt.Errorf("funding did not advance chain height beyond %d", before)
		}
		if balance := s.wallet.spendableBalance(); balance > bestBalance {
			bestBalance, bestHeight = balance, height
		} else if height-bestHeight > maturity {
			return fmt.Errorf("no increase in spendable balance in %d blocks, check the node mining address", height-bestHeight)
		}
	}
	return nil
}

func (s *simulator) sendRawTx(tx *wire.MsgTx) (string, error) {
	txHash, err := s.client.SendRawTransaction(tx, true)
	if err != nil {
		return "", err
	}

	// The primary has already accepted the transaction. A secondary
	// failure must not make its inputs appear available again.
	s.wallet.applyBroadcast(tx)
	if s.mirrorClient != nil {
		if _, err := s.mirrorClient.SendRawTransaction(tx, true); err != nil && !isIgnorableMirrorErr(err) {
			return txHash.String(), fmt.Errorf("primary accepted %s, mirror broadcast: %w", txHash, err)
		}
	}

	return txHash.String(), nil
}

func (s *simulator) prepareUTXOs(target int, outputValue, feeRate btcutil.Amount,
	fanoutSize int) error {
	return s.prepareWalletUTXOs(target, outputValue, feeRate, fanoutSize, s.wallet)
}

// preparationBudget checks the target before any node calls or allocations.
// Keep the existing funding margin, but never let a product or sum wrap.
func preparationBudget(target int, value, feeRate btcutil.Amount, fanout int) (btcutil.Amount, error) {
	if target < 0 {
		return 0, fmt.Errorf("negative UTXO target")
	}
	if target == 0 {
		return 0, nil
	}
	if value <= defaultDustThreshold {
		return 0, fmt.Errorf("payment output %d is dust", value)
	}
	if fanout <= 0 || min(target, fanout) > wire.MaxBlockPayload/wire.MinTxOutPayload {
		return 0, fmt.Errorf("invalid fanout size %d", fanout)
	}
	if feeRate < 0 || feeRate > (math.MaxInt64-btcutil.Amount(btcutil.MaxSatoshi))/wire.MaxBlockPayload {
		return 0, fmt.Errorf("invalid fee rate %d", feeRate)
	}
	if btcutil.Amount(target) > btcutil.MaxSatoshi/value {
		return 0, fmt.Errorf("target value exceeds maximum amount")
	}
	total := btcutil.Amount(target) * value
	margin := (btcutil.Amount(target/fanout) + 2) * 20_000
	if margin > btcutil.MaxSatoshi-total {
		return 0, fmt.Errorf("funding margin exceeds maximum amount")
	}
	return total + margin, nil
}

func (s *simulator) prepareWalletUTXOs(target int, outputValue, feeRate btcutil.Amount,
	fanoutSize int, recipient *wallet) error {
	if fanoutSize == 0 {
		fanoutSize = defaultFanoutSize
	}
	required, err := preparationBudget(target, outputValue, feeRate, fanoutSize)
	if err != nil || target == 0 {
		return err
	}
	if recipient == nil {
		return fmt.Errorf("recipient wallet is nil")
	}

	if err := s.syncChain(); err != nil {
		return err
	}
	if recipient != s.wallet {
		if err := s.syncWallet(recipient); err != nil {
			return err
		}
	}
	if recipient.spendableCount() >= target {
		return nil
	}

	before := s.wallet.currentHeight
	if err := s.ensureSpendableBalance(required); err != nil {
		return err
	}
	if recipient != s.wallet && s.wallet.currentHeight != before {
		if err := s.syncWallet(recipient); err != nil {
			return err
		}
	}

	// Funding may have matured enough outputs without a fanout transaction.
	missing := target - recipient.spendableCount()
	if missing <= 0 {
		return nil
	}
	for missing > 0 {
		batch := fanoutSize
		if batch > missing {
			batch = missing
		}

		var tx *wire.MsgTx
		var err error
		if recipient == s.wallet {
			amounts := make([]btcutil.Amount, batch)
			for i := range amounts {
				amounts[i] = outputValue
			}
			tx, err = s.wallet.createOutputsTx(amounts, feeRate, selectLargestConfirmed, true)
		} else {
			addresses, addrErr := recipient.km.newAddresses(batch)
			if addrErr != nil {
				return fmt.Errorf("allocate recipient addresses: %w", addrErr)
			}
			outputs := make([]paymentOutput, 0, len(addresses))
			for _, addr := range addresses {
				outputs = append(outputs, paymentOutput{Address: addr, Amount: outputValue})
			}
			tx, err = s.wallet.createPaymentTx(outputs, feeRate, selectLargestConfirmed, true)
		}
		if err != nil {
			return fmt.Errorf("build fanout tx: %w", err)
		}

		if _, err := s.sendRawTx(tx); err != nil {
			return fmt.Errorf("broadcast fanout tx: %w", err)
		}

		missing -= batch
	}

	if _, err := s.mineBlocks(1); err != nil {
		return fmt.Errorf("confirm fanout txs: %w", err)
	}
	if err := s.syncChain(); err != nil {
		return err
	}
	if recipient != s.wallet {
		if err := s.syncWallet(recipient); err != nil {
			return err
		}
	}

	if count := recipient.spendableCount(); count < target {
		return fmt.Errorf("prepared %d spendable UTXOs, expected at least %d", count, target)
	}
	return nil
}

func isIgnorableMirrorErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already have transaction") ||
		strings.Contains(msg, "already exists") ||
		strings.Contains(msg, "already in the mempool")
}

func feeRateForAttempt(baseFee btcutil.Amount, attempt int) btcutil.Amount {
	if baseFee <= 0 {
		baseFee = btcutil.Amount(defaultFeeRate)
	}

	multipliers := []int64{1, 1, 2, 2, 3, 5, 8, 13}
	multiplier := multipliers[attempt%len(multipliers)]
	adjusted := baseFee * btcutil.Amount(multiplier)
	if adjusted < 1 {
		return 1
	}
	return adjusted
}

func newSpamRandomizer(baseValue btcutil.Amount, valueMinSat, valueMaxSat int64,
	randomizeInputs bool, randSeed int64) (*spamRandomizer, error) {

	effectiveMin := baseValue
	effectiveMax := baseValue
	if valueMinSat > 0 {
		effectiveMin = btcutil.Amount(valueMinSat)
	}
	if valueMaxSat > 0 {
		effectiveMax = btcutil.Amount(valueMaxSat)
	}
	if valueMinSat > 0 && valueMaxSat == 0 {
		effectiveMax = baseValue
	}
	if valueMaxSat > 0 && valueMinSat == 0 {
		effectiveMin = baseValue
	}
	if effectiveMin <= 0 || effectiveMax <= 0 {
		return nil, fmt.Errorf("transaction values must be positive")
	}
	if effectiveMin > effectiveMax {
		return nil, fmt.Errorf("value-min must be less than or equal to value-max")
	}

	randomizeValue := valueMinSat > 0 || valueMaxSat > 0
	if !randomizeValue && !randomizeInputs {
		return nil, nil
	}

	if randSeed == 0 {
		randSeed = time.Now().UnixNano()
	}

	return &spamRandomizer{
		valueMin:        effectiveMin,
		valueMax:        effectiveMax,
		randomizeValue:  randomizeValue,
		randomizeInputs: randomizeInputs,
		seed:            randSeed,
		rng:             rand.New(rand.NewSource(randSeed)),
	}, nil
}

func (r *spamRandomizer) txValue(defaultValue btcutil.Amount) btcutil.Amount {
	if r == nil {
		return defaultValue
	}
	if !r.randomizeValue || r.rng == nil || r.valueMin == r.valueMax {
		if r.randomizeValue {
			return r.valueMin
		}
		return defaultValue
	}

	return r.valueMin + btcutil.Amount(r.rng.Int63n(int64(r.valueMax-r.valueMin+1)))
}

func (r *spamRandomizer) selectionMode(base selectionMode) selectionMode {
	if r == nil || !r.randomizeInputs {
		return base
	}

	switch base {
	case selectPendingFirst:
		return selectRandomPendingFirst
	case selectSmallestConfirmed, selectLargestConfirmed:
		return selectRandomConfirmed
	default:
		return base
	}
}

func (r *spamRandomizer) splitValue(total btcutil.Amount, outputs int) []btcutil.Amount {
	if r == nil || !r.randomizeValue || r.rng == nil {
		return splitValue(total, outputs)
	}
	return splitValueRandom(total, outputs, r.rng)
}

func splitValueRandom(total btcutil.Amount, outputs int, rng *rand.Rand) []btcutil.Amount {
	if outputs <= 1 || rng == nil {
		return []btcutil.Amount{total}
	}

	minPart := defaultDustThreshold + 1
	required := minPart * btcutil.Amount(outputs)
	if total < required {
		return splitValue(total, outputs)
	}

	parts := make([]btcutil.Amount, outputs)
	remaining := total
	for i := 0; i < outputs-1; i++ {
		remainingOutputs := outputs - i - 1
		maxPart := remaining - minPart*btcutil.Amount(remainingOutputs)
		if maxPart <= minPart {
			parts[i] = minPart
		} else {
			parts[i] = minPart + btcutil.Amount(rng.Int63n(int64(maxPart-minPart+1)))
		}
		remaining -= parts[i]
	}
	parts[outputs-1] = remaining
	rng.Shuffle(len(parts), func(i, j int) {
		parts[i], parts[j] = parts[j], parts[i]
	})
	return parts
}

func (s *simulator) buildConflictPair(feeRate btcutil.Amount, mode selectionMode) (*wire.MsgTx, *wire.MsgTx, error) {
	selected, err := s.wallet.selectUTXOs(mode, false, 1)
	if err != nil {
		return nil, nil, err
	}

	primary, err := s.wallet.createSweepFromUTXOs(selected, feeRate)
	if err != nil {
		return nil, nil, err
	}

	conflictFee := feeRate * 2
	if conflictFee <= feeRate {
		conflictFee = feeRate + 1
	}
	conflict, err := s.wallet.createSweepFromUTXOs(selected, conflictFee)
	if err != nil {
		return nil, nil, err
	}

	return primary, conflict, nil
}

func (s *simulator) spam(count int, value, feeRate btcutil.Amount, mode string,
	pace time.Duration, randomizer *spamRandomizer) (spamStats, error) {
	if err := s.syncChain(); err != nil {
		return spamStats{}, err
	}

	stats := spamStats{Mode: strings.ToLower(mode)}
	if count <= 0 {
		return stats, nil
	}

	for i := 0; i < count; i++ {
		stats.Attempted++
		currentValue := value
		if randomizer != nil {
			currentValue = randomizer.txValue(value)
		}

		var (
			tx  *wire.MsgTx
			err error
		)

		switch stats.Mode {
		case "simple":
			tx, err = s.wallet.createOutputsTx(
				[]btcutil.Amount{currentValue}, feeRate,
				randomizer.selectionMode(selectSmallestConfirmed), false,
			)

		case "mixed":
			switch {
			case i > 0 && i%17 == 0:
				tx, err = s.wallet.createSelfTransferTx(
					feeRate, randomizer.selectionMode(selectPendingFirst), true,
				)
			case i > 0 && i%9 == 0:
				tx, err = s.wallet.createOutputsTx(
					randomizer.splitValue(currentValue, 3), feeRate,
					randomizer.selectionMode(selectSmallestConfirmed), false,
				)
			case i > 0 && i%4 == 0:
				tx, err = s.wallet.createOutputsTx(
					randomizer.splitValue(currentValue, 2), feeRate,
					randomizer.selectionMode(selectSmallestConfirmed), false,
				)
			default:
				tx, err = s.wallet.createOutputsTx(
					[]btcutil.Amount{currentValue}, feeRate,
					randomizer.selectionMode(selectSmallestConfirmed), false,
				)
			}

		case "chain":
			tx, err = s.wallet.createSelfTransferTx(
				feeRate, randomizer.selectionMode(selectPendingFirst), true,
			)

		case "consolidate":
			tx, err = s.wallet.createSweepTx(
				defaultConsolidateInputs, feeRate,
				randomizer.selectionMode(selectSmallestConfirmed), false,
			)

		case "feemarket":
			currentFee := feeRateForAttempt(feeRate, i)
			switch {
			case i > 0 && i%11 == 0:
				tx, err = s.wallet.createSweepTx(
					3, currentFee, randomizer.selectionMode(selectSmallestConfirmed), false,
				)
			case i > 0 && i%6 == 0:
				tx, err = s.wallet.createOutputsTx(
					randomizer.splitValue(currentValue, 2), currentFee,
					randomizer.selectionMode(selectSmallestConfirmed), false,
				)
			default:
				tx, err = s.wallet.createOutputsTx(
					[]btcutil.Amount{currentValue}, currentFee,
					randomizer.selectionMode(selectSmallestConfirmed), false,
				)
			}

		case "conflict":
			primary, conflict, err := s.buildConflictPair(
				feeRate, randomizer.selectionMode(selectSmallestConfirmed),
			)
			if err != nil {
				return stats, err
			}

			if _, err := s.sendRawTx(primary); err != nil {
				return stats, fmt.Errorf("broadcast primary conflict tx: %w", err)
			}
			stats.Accepted++

			if _, err := s.client.SendRawTransaction(conflict, true); err != nil {
				stats.Rejected++
				if stats.LastRejectReason == "" {
					stats.LastRejectReason = err.Error()
				}
			} else {
				s.wallet.applyBroadcast(conflict)
				stats.Accepted++
			}

			if pace > 0 {
				time.Sleep(pace)
			}
			continue

		default:
			return stats, fmt.Errorf("unsupported spam mode %q", mode)
		}
		if err != nil {
			return stats, err
		}

		if _, err := s.sendRawTx(tx); err != nil {
			return stats, err
		}
		stats.Accepted++

		if pace > 0 {
			time.Sleep(pace)
		}
	}

	return stats, nil
}

func runMiningAddr(args []string) error {
	var cfg cliConfig
	fs := flag.NewFlagSet("miningaddr", flag.ContinueOnError)
	addCommonFlags(fs, &cfg, false)
	if err := parseCommandFlags(fs, args); err != nil {
		return err
	}

	net, err := resolveNetwork(cfg.network)
	if err != nil {
		return err
	}

	km, err := openKeyManager(cfg.stateFile, net, cfg.seedTag)
	if err != nil {
		return err
	}

	addr, err := km.miningAddress()
	if err != nil {
		return err
	}

	_, err = fmt.Fprintln(os.Stdout, addr.EncodeAddress())
	return err
}

func runNewAddr(args []string) error {
	var cfg cliConfig
	fs := flag.NewFlagSet("newaddr", flag.ContinueOnError)
	addCommonFlags(fs, &cfg, false)
	if err := parseCommandFlags(fs, args); err != nil {
		return err
	}

	net, err := resolveNetwork(cfg.network)
	if err != nil {
		return err
	}

	release, err := lockStateFile(cfg.stateFile, time.Second)
	if err != nil {
		return err
	}
	defer release()
	km, err := openKeyManager(cfg.stateFile, net, cfg.seedTag)
	if err != nil {
		return err
	}
	addr, _, err := km.newAddress()
	if err != nil {
		return err
	}
	if err := km.save(cfg.stateFile); err != nil {
		return err
	}

	if _, err := fmt.Fprintln(os.Stdout, addr.EncodeAddress()); err != nil {
		return fmt.Errorf("address index saved but could not print address: %w", err)
	}
	return nil
}

func runStatus(args []string) error {
	var cfg cliConfig
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	addCommonFlags(fs, &cfg, true)
	if err := parseCommandFlags(fs, args); err != nil {
		return err
	}

	sim, err := newSimulator(cfg)
	if err != nil {
		return err
	}
	defer sim.close()

	mempoolCount, err := sim.syncSnapshot(sim.wallet)
	if err != nil {
		return err
	}

	addr, err := sim.wallet.km.miningAddress()
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(os.Stdout,
		"network=%s\nheight=%d\nmining_address=%s\nnext_index=%d\n"+
			"confirmed_utxos=%d\nspendable_utxos=%d\nspendable_balance_sat=%d\nmempool_txs=%d\n",
		sim.net.Name, sim.wallet.currentHeight, addr.EncodeAddress(), sim.wallet.km.nextIndex,
		sim.wallet.totalConfirmedCount(), sim.wallet.spendableCount(),
		int64(sim.wallet.spendableBalance()), mempoolCount)
	return err
}

func runPrepare(args []string) error {
	var cfg cliConfig
	var (
		targetUTXOs        int
		valueSat           int64
		feeRateSat         int64
		fanoutSize         int
		recipientStateFile string
		recipientSeedTag   string
	)

	fs := flag.NewFlagSet("prepare", flag.ContinueOnError)
	addCommonFlags(fs, &cfg, true)
	fs.IntVar(&targetUTXOs, "utxos", 512, "target spendable UTXO count")
	fs.Int64Var(&valueSat, "value", defaultPrepareValue, "fanout output value in sat")
	fs.Int64Var(&feeRateSat, "fee-rate", defaultFeeRate, "fee rate in sat/vB")
	fs.IntVar(&fanoutSize, "fanout-size", defaultFanoutSize, "outputs per fanout transaction")
	fs.StringVar(&recipientStateFile, "recipient-statefile", "", "optional external recipient wallet state file")
	fs.StringVar(&recipientSeedTag, "recipient-seed-tag", "", "deterministic namespace for the recipient wallet")
	if err := parseCommandFlags(fs, args); err != nil {
		return err
	}

	sim, err := newUpdatingSimulator(cfg)
	if err != nil {
		return err
	}
	defer sim.close()
	updates := []stateUpdate{sim.wallet.km.trackState(cfg.stateFile)}

	recipientWallet := sim.wallet
	if recipientStateFile != "" {
		release, err := lockStateFile(recipientStateFile, 0)
		if err != nil {
			return err
		}
		defer release()
		recipientKM, err := loadKeyManager(recipientStateFile, sim.net, recipientSeedTag)
		if err != nil {
			return err
		}
		recipientWallet = newWallet(recipientKM)
		updates = append(updates, recipientKM.trackState(recipientStateFile))
	}

	err = sim.prepareWalletUTXOs(targetUTXOs, btcutil.Amount(valueSat),
		btcutil.Amount(feeRateSat), fanoutSize, recipientWallet)
	if err := saveUpdates(err, updates...); err != nil {
		return err
	}

	mempoolCount, err := sim.mempoolCount()
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(os.Stdout,
		"prepared_utxos=%d\nprepared_balance_sat=%d\nmempool_txs=%d\n",
		recipientWallet.spendableCount(), int64(recipientWallet.spendableBalance()), mempoolCount)
	if err == nil && recipientStateFile != "" {
		_, err = fmt.Fprintf(os.Stdout, "recipient_statefile=%s\n", recipientStateFile)
	}
	if err != nil {
		return fmt.Errorf("wallet state saved but could not print prepare result: %w", err)
	}
	return nil
}

func runSpam(args []string) error {
	var cfg cliConfig
	var (
		count        int
		valueSat     int64
		feeRateSat   int64
		mode         string
		prepareUTXOs int
		prepareValue int64
		fanoutSize   int
		paceMs       int
		valueMinSat  int64
		valueMaxSat  int64
		randomInputs bool
		randSeed     int64
	)

	fs := flag.NewFlagSet("spam", flag.ContinueOnError)
	addCommonFlags(fs, &cfg, true)
	fs.IntVar(&count, "count", 100, "number of transactions to inject")
	fs.Int64Var(&valueSat, "value", defaultSpamValue, "total recipient value per transaction in sat")
	fs.Int64Var(&feeRateSat, "fee-rate", defaultFeeRate, "fee rate in sat/vB")
	fs.StringVar(&mode, "mode", "simple", "traffic mode: simple|mixed|chain|consolidate|feemarket|conflict")
	fs.IntVar(&prepareUTXOs, "prepare", 0, "ensure this many spendable UTXOs before spamming")
	fs.Int64Var(&prepareValue, "prepare-value", defaultPrepareValue, "prepared UTXO value in sat")
	fs.IntVar(&fanoutSize, "fanout-size", defaultFanoutSize, "outputs per fanout transaction")
	fs.IntVar(&paceMs, "pace-ms", 0, "sleep between broadcasts in milliseconds")
	fs.Int64Var(&valueMinSat, "value-min", 0, "minimum recipient value per transaction in sat (uses --value as the other bound if omitted)")
	fs.Int64Var(&valueMaxSat, "value-max", 0, "maximum recipient value per transaction in sat (uses --value as the other bound if omitted)")
	fs.BoolVar(&randomInputs, "randomize-inputs", false, "randomize spendable input selection while keeping runs reproducible with --rand-seed")
	fs.Int64Var(&randSeed, "rand-seed", 0, "seed for randomized traffic; defaults to current time when randomization is enabled")
	if err := parseCommandFlags(fs, args); err != nil {
		return err
	}

	sim, err := newUpdatingSimulator(cfg)
	if err != nil {
		return err
	}
	defer sim.close()

	randomizer, err := newSpamRandomizer(
		btcutil.Amount(valueSat), valueMinSat, valueMaxSat, randomInputs, randSeed,
	)
	if err != nil {
		return err
	}
	if randomizer != nil && randomizer.randomizeInputs {
		sim.wallet.setRandSeed(randomizer.seed)
	}

	update := sim.wallet.km.trackState(cfg.stateFile)
	if prepareUTXOs > 0 {
		if err := sim.prepareUTXOs(
			prepareUTXOs, btcutil.Amount(prepareValue),
			btcutil.Amount(feeRateSat), fanoutSize,
		); err != nil {
			return saveUpdates(err, update)
		}
	}

	stats, err := sim.spam(
		count, btcutil.Amount(valueSat), btcutil.Amount(feeRateSat),
		mode, time.Duration(paceMs)*time.Millisecond, randomizer,
	)
	if err != nil {
		err = fmt.Errorf("accepted=%d rejected=%d: %w",
			stats.Accepted, stats.Rejected, err)
	}
	if err := saveUpdates(err, update); err != nil {
		return err
	}

	mempoolCount, err := sim.mempoolCount()
	if err != nil {
		return err
	}

	fmt.Printf("attempted=%d\n", stats.Attempted)
	fmt.Printf("accepted=%d\n", stats.Accepted)
	fmt.Printf("rejected=%d\n", stats.Rejected)
	fmt.Printf("mode=%s\n", strings.ToLower(mode))
	if randomizer != nil {
		fmt.Printf("random_seed=%d\n", randomizer.seed)
		if randomizer.randomizeValue {
			fmt.Printf("value_range_sat=%d-%d\n", int64(randomizer.valueMin), int64(randomizer.valueMax))
		}
		if randomizer.randomizeInputs {
			fmt.Printf("randomize_inputs=true\n")
		}
	}
	if stats.LastRejectReason != "" {
		reason := strings.ReplaceAll(stats.LastRejectReason, "\n", " ")
		fmt.Printf("last_reject_reason=%s\n", reason)
	}
	fmt.Printf("mempool_txs=%d\n", mempoolCount)
	return nil
}

func printUsage() {
	fmt.Println("Usage: devnetsim <command> [flags]")
	fmt.Println("")
	fmt.Println("Commands:")
	fmt.Println("  miningaddr  Print the deterministic network mining address")
	fmt.Println("  newaddr     Allocate and print a new deterministic wallet address")
	fmt.Println("  status      Show wallet and mempool state")
	fmt.Println("  prepare     Pre-build confirmed UTXOs for later traffic")
	fmt.Println("  spam        Inject batches of realistic transactions")
}
