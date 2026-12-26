// Copyright (c) 2016-2017 The btcsuite developers
// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpctest

import (
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/btcsuite/btcd/wire"
)

const (
	// These constants define the minimum and maximum p2p and rpc port
	// numbers used by a test harness.  The min port is inclusive while the
	// max port is exclusive.
	minPeerPort = 10000
	maxPeerPort = 35000
	minRPCPort  = maxPeerPort
	maxRPCPort  = 60000

	// BlockVersion is the default block version used when generating
	// blocks.
	BlockVersion = 4

	// DefaultMaxConnectionRetries is the default number of times we re-try
	// to connect to the node after starting it.
	DefaultMaxConnectionRetries = 20

	// DefaultConnectionRetryTimeout is the default duration we wait between
	// two connection attempts.
	DefaultConnectionRetryTimeout = 50 * time.Millisecond
)

var (
	// current number of active test nodes.
	numTestInstances = 0

	// testInstances is a private package-level slice used to keep track of
	// all active test harnesses. This global can be used to perform
	// various "joins", shutdown several active harnesses after a test,
	// etc.
	testInstances = make(map[string]*Harness)

	// Protects the registry and shared test executable.
	harnessStateMtx sync.RWMutex

	// ListenAddressGenerator is a function that is used to generate two
	// listen addresses (host:port), one for the P2P listener and one for
	// the RPC listener. This is exported to allow overwriting of the
	// default behavior when a custom test harness needs explicit ports.
	ListenAddressGenerator = generateListeningAddresses

	// defaultNodePort is the start of the range for listening ports of
	// harness nodes. Ports are monotonically increasing starting from this
	// number and are determined by the results of nextAvailablePort().
	defaultNodePort uint32 = 8333

	// ListenerFormat is the format string that is used to generate local
	// listener addresses.
	ListenerFormat = "127.0.0.1:%d"

	// lastPort is the last port determined to be free for use by a new
	// node. It should be used atomically.
	lastPort uint32 = defaultNodePort
)

// HarnessTestCase represents a test-case which utilizes an instance of the
// Harness to exercise functionality.
type HarnessTestCase func(r *Harness, t *testing.T)

// Harness fully encapsulates an active btcd process to provide a unified
// platform for creating rpc driven integration tests involving btcd. The
// active btcd node will typically be run in simnet mode in order to allow for
// easy generation of test blockchains.  The active btcd process is fully
// managed by Harness, which handles the necessary initialization, and teardown
// of the process along with any temporary directories created as a result.
// Multiple Harness instances may be run concurrently, in order to allow for
// testing complex scenarios involving multiple nodes. The harness also
// includes an in-memory wallet to streamline various classes of tests.
type Harness struct {
	// ActiveNet is the parameters of the blockchain the Harness belongs
	// to.
	ActiveNet *chaincfg.Params

	// MaxConnRetries is the maximum number of times we re-try to connect to
	// the node after starting it.
	MaxConnRetries int

	// ConnectionRetryTimeout is the duration we wait between two connection
	// attempts.
	ConnectionRetryTimeout time.Duration

	Client      *rpcclient.Client
	BatchClient *rpcclient.Client
	node        *node
	handlers    *rpcclient.NotificationHandlers

	wallet *memWallet

	testNodeDir string
	nodeNum     int

	lifecycle sync.Mutex
	sync.Mutex
}

// New creates and initializes new instance of the rpc test harness.
// Optionally, websocket handlers and a specified configuration may be passed.
// In the case that a nil config is passed, a default configuration will be
// used. If a custom btcd executable is specified, it will be used to start the
// harness node. Otherwise a new binary is built on demand.
//
// NOTE: This function is safe for concurrent access.
func New(activeNet *chaincfg.Params, handlers *rpcclient.NotificationHandlers,
	extraArgs []string, customExePath string) (h *Harness, err error) {

	harnessStateMtx.Lock()
	defer harnessStateMtx.Unlock()

	if activeNet == nil {
		return nil, fmt.Errorf("rpctest.New requires network parameters")
	}
	// Several nodes may share a flag slice, including spare capacity.
	// Keep every node's network and mining flags private to that instance.
	extraArgs = slices.Clone(extraArgs)
	switch activeNet.Net {
	case wire.MainNet:
		// No extra flags since mainnet is the default
	case wire.TestNet3:
		extraArgs = append(extraArgs, "--testnet")
	case wire.TestNet4:
		extraArgs = append(extraArgs, "--testnet4")
	case wire.TestNet:
		extraArgs = append(extraArgs, "--regtest")
	case wire.SimNet:
		extraArgs = append(extraArgs, "--simnet")
	case wire.ObtcMainNet:
		extraArgs = append(extraArgs, "--obtcmainnet")
	case wire.ObtcMainNet72h:
		extraArgs = append(extraArgs, "--obtcmainnet72h")
	case wire.ObtcTestNet:
		extraArgs = append(extraArgs, "--obtctestnet")
	case wire.ObtcRegNet:
		extraArgs = append(extraArgs, "--obtcregtest")
	default:
		return nil, fmt.Errorf("rpctest.New must be called with one " +
			"of the supported chain networks")
	}

	testDir, err := baseDir()
	if err != nil {
		return nil, err
	}

	nodeTestData, err := os.MkdirTemp(testDir, "rpc-node")
	if err != nil {
		return nil, err
	}
	defer func() {
		if h == nil {
			cleanupErr := errors.Join(os.RemoveAll(nodeTestData), removeUnusedExecutable())
			if cleanupErr != nil {
				err = errors.Join(err, cleanupErr)
			}
		}
	}()

	certFile := filepath.Join(nodeTestData, "rpc.cert")
	keyFile := filepath.Join(nodeTestData, "rpc.key")
	if err := genCertPair(certFile, keyFile); err != nil {
		return nil, err
	}

	wallet, err := newMemWallet(activeNet, uint32(numTestInstances))
	if err != nil {
		return nil, err
	}

	miningAddr := fmt.Sprintf("--miningaddr=%s", wallet.coinbaseAddr)
	extraArgs = append(extraArgs, miningAddr)

	config, err := newConfig(
		nodeTestData, certFile, keyFile, extraArgs, customExePath,
	)
	if err != nil {
		return nil, err
	}

	// Generate p2p+rpc listening addresses.
	config.listen, config.rpcListen = ListenAddressGenerator()

	// Create the testing node bounded to the simnet.
	node, err := newNode(config, nodeTestData)
	if err != nil {
		return nil, err
	}

	nodeNum := numTestInstances
	numTestInstances++

	// A caller may use the same handlers for several nodes. Attach the
	// wallet only to this harness's copy of the callback table.
	var callbacks rpcclient.NotificationHandlers
	if handlers != nil {
		callbacks = *handlers
	}
	handlers = &callbacks

	// If a handler for the OnFilteredBlock{Connected,Disconnected} callback
	// callback has already been set, then create a wrapper callback which
	// executes both the currently registered callback and the mem wallet's
	// callback.
	if handlers.OnFilteredBlockConnected != nil {
		obc := handlers.OnFilteredBlockConnected
		handlers.OnFilteredBlockConnected = func(height int32, header *wire.BlockHeader, filteredTxns []*btcutil.Tx) {
			wallet.IngestBlock(height, header, filteredTxns)
			obc(height, header, filteredTxns)
		}
	} else {
		// Otherwise, we can claim the callback ourselves.
		handlers.OnFilteredBlockConnected = wallet.IngestBlock
	}
	if handlers.OnFilteredBlockDisconnected != nil {
		obd := handlers.OnFilteredBlockDisconnected
		handlers.OnFilteredBlockDisconnected = func(height int32, header *wire.BlockHeader) {
			wallet.UnwindBlock(height, header)
			obd(height, header)
		}
	} else {
		handlers.OnFilteredBlockDisconnected = wallet.UnwindBlock
	}

	h = &Harness{
		handlers:               handlers,
		node:                   node,
		MaxConnRetries:         DefaultMaxConnectionRetries,
		ConnectionRetryTimeout: DefaultConnectionRetryTimeout,
		testNodeDir:            nodeTestData,
		ActiveNet:              activeNet,
		nodeNum:                nodeNum,
		wallet:                 wallet,
	}

	// Track this newly created test instance within the package level
	// global map of all active test instances.
	testInstances[h.testNodeDir] = h

	return h, nil
}

func (h *Harness) registered() bool {
	harnessStateMtx.RLock()
	defer harnessStateMtx.RUnlock()
	return testInstances[h.testNodeDir] == h
}

// SetUp initializes the rpc test state. Initialization includes: starting up a
// simnet node, creating a websockets client and connecting to the started
// node, and finally: optionally generating and submitting a testchain with a
// configurable number of mature coinbase outputs. Failed initialization
// releases the harness and its temporary directory. Calling TearDown again
// is safe.
//
// SetUp and TearDown are serialized per harness.
func (h *Harness) SetUp(createTestChain bool, numMatureOutputs uint32) (err error) {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if !h.registered() {
		return fmt.Errorf("harness already torn down")
	}
	if h.node.cmd.Process != nil {
		return fmt.Errorf("harness node already started")
	}
	defer func() {
		if err != nil {
			if cleanupErr := h.tearDown(); cleanupErr != nil {
				err = errors.Join(err, cleanupErr)
			}
		}
	}()

	var numToGenerate uint32
	if createTestChain && numMatureOutputs != 0 {
		// Heights are signed even though generate accepts a uint32.
		maturity := uint32(h.ActiveNet.CoinbaseMaturity)
		if numMatureOutputs > math.MaxInt32-maturity {
			return fmt.Errorf("test chain height exceeds %d blocks", math.MaxInt32)
		}
		numToGenerate = maturity + numMatureOutputs
	}
	if err := h.checkRetrySchedule(); err != nil {
		return err
	}

	// Start the btcd node itself.
	if err := h.node.start(); err != nil {
		return fmt.Errorf("error starting node: %w", err)
	}
	if err := h.connectRPCClient(); err != nil {
		return fmt.Errorf("error connecting RPC client: %w", err)
	}

	h.wallet.Start()

	// Filter transactions that pay to the coinbase associated with the
	// wallet.
	filterAddrs := []btcutil.Address{h.wallet.coinbaseAddr}
	if err := h.Client.LoadTxFilter(true, filterAddrs, nil); err != nil {
		return err
	}

	// Ensure btcd properly dispatches our registered call-back for each new
	// block. Otherwise, the memWallet won't function properly.
	if err := h.Client.NotifyBlocks(); err != nil {
		return err
	}

	// Create a test chain with the desired number of mature coinbase
	// outputs.
	if numToGenerate != 0 {
		_, err := h.Client.Generate(numToGenerate)
		if err != nil {
			return err
		}
	}

	return h.waitForWallet(nodeSyncTimeout)
}

// tearDown stops the running rpc test instance.  All created processes are
// killed, and temporary directories removed.
//
// The caller holds h.lifecycle. Never hold the registry lock while
// waiting for a client callback, wallet update, or child process to finish.
func (h *Harness) tearDown() error {
	if !h.registered() {
		return nil
	}
	if h.Client != nil {
		h.Client.Shutdown()
		h.Client.WaitForShutdown()
	}

	if h.BatchClient != nil {
		h.BatchClient.Shutdown()
		h.BatchClient.WaitForShutdown()
	}

	h.wallet.Stop()
	stopErr := h.node.shutdown()
	if stopErr != nil && h.node.cmd.ProcessState == nil {
		// Keep an unreaped process registered for another attempt.
		return stopErr
	}

	if err := os.RemoveAll(h.testNodeDir); err != nil {
		return errors.Join(stopErr, err)
	}

	harnessStateMtx.Lock()
	defer harnessStateMtx.Unlock()
	delete(testInstances, h.testNodeDir)
	return errors.Join(stopErr, removeUnusedExecutable())
}

// TearDown stops the running rpc test instance. All created processes are
// killed, and temporary directories removed.
//
// Concurrent callers wait for an in-progress setup or teardown to finish.
func (h *Harness) TearDown() error {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()

	return h.tearDown()
}

// checkRetrySchedule ensures that every delay in the linear backoff
// fits in a duration before starting a child or making the first dial.
func (h *Harness) checkRetrySchedule() error {
	if h.MaxConnRetries <= 0 {
		return fmt.Errorf("MaxConnRetries must be positive")
	}
	if h.ConnectionRetryTimeout < 0 || (h.MaxConnRetries > 1 &&
		h.ConnectionRetryTimeout > math.MaxInt64/time.Duration(h.MaxConnRetries-1)) {
		return fmt.Errorf("invalid ConnectionRetryTimeout for %d attempts", h.MaxConnRetries)
	}
	return nil
}

// connectRPCClient retries the WebSocket dial while the node starts. The
// HTTP client is lazy, so constructing it cannot tell us the node is ready.
func (h *Harness) connectRPCClient() error {
	if err := h.checkRetrySchedule(); err != nil {
		return err
	}
	var client, batchClient *rpcclient.Client
	var err error

	rpcConf := h.RPCConfig()
	batchConf := h.RPCConfig()
	batchConf.HTTPPostMode = true
	for i := 0; i < h.MaxConnRetries; i++ {
		if i > 0 {
			time.Sleep(time.Duration(i) * h.ConnectionRetryTimeout)
		}
		client, err = rpcclient.New(&rpcConf, h.handlers)
		if err == nil {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("RPC connection failed after %d attempts: %w",
			h.MaxConnRetries, err)
	}
	batchClient, err = rpcclient.NewBatch(&batchConf)
	if err != nil {
		client.Shutdown()
		client.WaitForShutdown()
		return fmt.Errorf("create batch client: %w", err)
	}

	h.Client = client
	h.wallet.SetRPCClient(client)
	h.BatchClient = batchClient
	return nil
}

// NewAddress returns a fresh address spendable by the Harness' internal
// wallet.
//
// This function is safe for concurrent access.
func (h *Harness) NewAddress() (btcutil.Address, error) {
	return h.wallet.NewAddress()
}

// ConfirmedBalance returns the confirmed balance of the Harness' internal
// wallet.
//
// This function is safe for concurrent access.
func (h *Harness) ConfirmedBalance() btcutil.Amount {
	return h.wallet.ConfirmedBalance()
}

// SendOutputs creates, signs, and finally broadcasts a transaction spending
// the harness' available mature coinbase outputs creating new outputs
// according to targetOutputs.
//
// This function is safe for concurrent access.
func (h *Harness) SendOutputs(targetOutputs []*wire.TxOut,
	feeRate btcutil.Amount) (*chainhash.Hash, error) {

	return h.wallet.SendOutputs(targetOutputs, feeRate)
}

// SendOutputsWithoutChange creates and sends a transaction that pays to the
// specified outputs while observing the passed fee rate and ignoring a change
// output. The passed fee rate should be expressed in sat/b.
//
// This function is safe for concurrent access.
func (h *Harness) SendOutputsWithoutChange(targetOutputs []*wire.TxOut,
	feeRate btcutil.Amount) (*chainhash.Hash, error) {

	return h.wallet.SendOutputsWithoutChange(targetOutputs, feeRate)
}

// CreateTransaction returns a fully signed transaction paying to the specified
// outputs while observing the desired fee rate. The passed fee rate should be
// expressed in satoshis-per-byte. The transaction being created can optionally
// include a change output indicated by the change boolean. Any unspent outputs
// selected as inputs for the crafted transaction are marked as unspendable in
// order to avoid potential double-spends by future calls to this method. If the
// created transaction is cancelled for any reason then the selected inputs MUST
// be freed via a call to UnlockOutputs. Otherwise, the locked inputs won't be
// returned to the pool of spendable outputs.
//
// This function is safe for concurrent access.
func (h *Harness) CreateTransaction(targetOutputs []*wire.TxOut,
	feeRate btcutil.Amount, change bool) (*wire.MsgTx, error) {

	return h.wallet.CreateTransaction(targetOutputs, feeRate, change)
}

// UnlockOutputs unlocks any outputs which were previously marked as
// unspendabe due to being selected to fund a transaction via the
// CreateTransaction method.
//
// This function is safe for concurrent access.
func (h *Harness) UnlockOutputs(inputs []*wire.TxIn) {
	h.wallet.UnlockOutputs(inputs)
}

// RPCConfig returns the harnesses current rpc configuration. This allows other
// potential RPC clients created within tests to connect to a given test
// harness instance.
func (h *Harness) RPCConfig() rpcclient.ConnConfig {
	cfg := h.node.config.rpcConnConfig()
	cfg.Params = h.ActiveNet.Name
	return cfg
}

// P2PAddress returns the harness' P2P listening address. This allows potential
// peers (such as SPV peers) created within tests to connect to a given test
// harness instance.
func (h *Harness) P2PAddress() string {
	return h.node.config.listen
}

// GenerateAndSubmitBlock creates a block whose contents include the passed
// transactions and submits it to the running simnet node. For generating
// blocks with only a coinbase tx, callers can simply pass nil instead of
// transactions to be mined. Additionally, a custom block version can be set by
// the caller. A blockVersion of -1 indicates that the current default block
// version should be used. An uninitialized time.Time should be used for the
// blockTime parameter if one doesn't wish to set a custom time.
//
// This function is safe for concurrent access.
func (h *Harness) GenerateAndSubmitBlock(txns []*btcutil.Tx, blockVersion int32,
	blockTime time.Time) (*btcutil.Block, error) {
	return h.GenerateAndSubmitBlockWithCustomCoinbaseOutputs(txns,
		blockVersion, blockTime, []wire.TxOut{})
}

// GenerateAndSubmitBlockWithCustomCoinbaseOutputs creates a block whose
// contents include the passed coinbase outputs and transactions and submits
// it to the running simnet node. For generating blocks with only a coinbase tx,
// callers can simply pass nil instead of transactions to be mined.
// Additionally, a custom block version can be set by the caller. A blockVersion
// of -1 indicates that the current default block version should be used. An
// uninitialized time.Time should be used for the blockTime parameter if one
// doesn't wish to set a custom time. The mineTo list of outputs will be added
// to the coinbase; this is not checked for correctness until the block is
// submitted; thus, it is the caller's responsibility to ensure that the outputs
// are correct. If the list is empty, the coinbase reward goes to the wallet
// managed by the Harness.
//
// This function is safe for concurrent access.
func (h *Harness) GenerateAndSubmitBlockWithCustomCoinbaseOutputs(
	txns []*btcutil.Tx, blockVersion int32, blockTime time.Time,
	mineTo []wire.TxOut) (*btcutil.Block, error) {

	h.Lock()
	defer h.Unlock()

	if blockVersion == -1 {
		blockVersion = BlockVersion
	}

	prevBlockHash, prevBlockHeight, err := h.Client.GetBestBlock()
	if err != nil {
		return nil, err
	}
	mBlock, err := h.Client.GetBlock(prevBlockHash)
	if err != nil {
		return nil, err
	}
	prevBlock := btcutil.NewBlock(mBlock)
	prevBlock.SetHeight(prevBlockHeight)

	// Create a new block including the specified transactions
	newBlock, err := CreateBlock(prevBlock, txns, blockVersion,
		blockTime, h.wallet.coinbaseAddr, mineTo, h.ActiveNet)
	if err != nil {
		return nil, err
	}

	// Submit the block to the simnet node.
	if err := h.Client.SubmitBlock(newBlock, nil); err != nil {
		return nil, err
	}

	return newBlock, nil
}

// generateListeningAddresses is a function that returns two listener
// addresses with unique ports and should be used to overwrite rpctest's
// default generator which is prone to use colliding ports.
func generateListeningAddresses() (string, string) {
	return fmt.Sprintf(ListenerFormat, NextAvailablePort()),
		fmt.Sprintf(ListenerFormat, NextAvailablePort())
}

// NextAvailablePort returns the first port that is available for listening by
// a new node. It coordinates across test processes by using a shared port
// cursor file protected by a lock file to avoid reusing the same recently
// closed ports across packages.
func NextAvailablePort() int {
	lockFile, portFile := globalPortStateFiles()
	return nextAvailablePortFromFile(lockFile, portFile)
}

// NextAvailablePortForProcess returns the first port that is available for
// listening by a new node, using a lock file to make sure concurrent access for
// parallel tasks within the same process don't re-use the same port. It panics
// if no port is found and the maximum available TCP port is reached.
func NextAvailablePortForProcess(pid int) int {
	lockFile := filepath.Join(
		os.TempDir(), fmt.Sprintf("rpctest-port-pid-%d.lock", pid),
	)
	portFile := filepath.Join(
		os.TempDir(), fmt.Sprintf("rpctest-port-pid-%d", pid),
	)
	return nextAvailablePortFromFile(lockFile, portFile)
}

// GenerateProcessUniqueListenerAddresses is a function that returns two
// listener addresses with unique ports per the given process id. This remains
// useful for tests that want isolated allocation state per worker process.
func GenerateProcessUniqueListenerAddresses(pid int) (string, string) {
	port1 := NextAvailablePortForProcess(pid)
	port2 := NextAvailablePortForProcess(pid)
	return fmt.Sprintf(ListenerFormat, port1),
		fmt.Sprintf(ListenerFormat, port2)
}

func globalPortStateFiles() (string, string) {
	testDir, err := baseDir()
	if err != nil {
		panic(fmt.Errorf("error preparing rpctest base dir: %w", err))
	}

	return filepath.Join(testDir, "rpctest-port.lock"),
		filepath.Join(testDir, "rpctest-port")
}

func nextAvailablePortFromFile(lockFile, portFile string) int {
	lockFileHandle := acquirePortLock(lockFile)
	defer releasePortLock(lockFileHandle, lockFile)

	lastAllocatedPort := readLastAllocatedPort(portFile)
	startPort := normalizePortCursor(lastAllocatedPort) + 1

	if port, ok := findAvailablePort(startPort, 65535); ok {
		writeLastAllocatedPort(portFile, port)
		return port
	}

	if port, ok := findAvailablePort(int(defaultNodePort)+1, startPort); ok {
		writeLastAllocatedPort(portFile, port)
		return port
	}

	panic("no ports available for listening")
}

func acquirePortLock(lockFile string) *os.File {
	timeout := time.After(time.Second)

	for {
		lockFileHandle, err := os.OpenFile(
			lockFile, os.O_CREATE|os.O_EXCL, 0600,
		)
		if err == nil {
			return lockFileHandle
		}

		select {
		case <-timeout:
			panic("timeout waiting for lock file")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func releasePortLock(lockFileHandle *os.File, lockFile string) {
	if lockFileHandle == nil {
		return
	}

	_ = lockFileHandle.Close()
	if err := os.Remove(lockFile); err != nil {
		panic(fmt.Errorf("couldn't remove lock file: %w", err))
	}
}

func readLastAllocatedPort(portFile string) int {
	port, err := os.ReadFile(portFile)
	if err != nil {
		if os.IsNotExist(err) {
			return int(defaultNodePort)
		}
		panic(fmt.Errorf("error reading port file: %w", err))
	}

	lastAllocatedPort, err := strconv.Atoi(strings.TrimSpace(string(port)))
	if err != nil {
		return int(defaultNodePort)
	}

	return lastAllocatedPort
}

func writeLastAllocatedPort(portFile string, port int) {
	err := os.WriteFile(portFile, []byte(strconv.Itoa(port)), 0600)
	if err != nil {
		panic(fmt.Errorf("error updating port file: %w", err))
	}
}

func normalizePortCursor(port int) int {
	if port < int(defaultNodePort) || port >= 65535 {
		return int(defaultNodePort)
	}

	return port
}

func findAvailablePort(startPort, endExclusive int) (int, bool) {
	for port := startPort; port < endExclusive; port++ {
		addr := fmt.Sprintf(ListenerFormat, port)
		l, err := net.Listen("tcp4", addr)
		if err != nil {
			continue
		}

		if err := l.Close(); err != nil {
			continue
		}

		atomic.StoreUint32(&lastPort, uint32(port))
		return port, true
	}

	return 0, false
}

// baseDir is the directory path of the temp directory for all rpctest files.
func baseDir() (string, error) {
	dirPath := filepath.Join(os.TempDir(), "btcd", "rpctest")
	err := os.MkdirAll(dirPath, 0755)
	return dirPath, err
}
