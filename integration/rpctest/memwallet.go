// Copyright (c) 2016-2017 The btcsuite developers
// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpctest

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"sync"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

var (
	// hdSeed is the BIP 32 seed used by the memWallet to initialize it's
	// HD root key. This value is hard coded in order to ensure
	// deterministic behavior across test runs.
	hdSeed = [chainhash.HashSize]byte{
		0x79, 0xa6, 0x1a, 0xdb, 0xc6, 0xe5, 0xa2, 0xe1,
		0x39, 0xd2, 0x71, 0x3a, 0x54, 0x6e, 0xc7, 0xc8,
		0x75, 0x63, 0x2e, 0x75, 0xf1, 0xdf, 0x9c, 0x3f,
		0xa6, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
)

// utxo represents an unspent output spendable by the memWallet. The maturity
// height of the transaction is recorded in order to properly observe the
// maturity period of direct coinbase outputs.
type utxo struct {
	pkScript       []byte
	value          btcutil.Amount
	keyIndex       uint32
	blockHeight    int32
	maturityHeight int32
	isLocked       bool
}

// isMature returns true if the target utxo is considered "mature" at the
// passed block height. Otherwise, false is returned.
func (u *utxo) isMature(height int32) bool {
	return height >= u.maturityHeight
}

func (u *utxo) isExpired(height int32, net *chaincfg.Params) bool {
	if net == nil {
		return false
	}

	expiryParams := chaincfg.GetExpiryParams(net)
	if expiryParams == nil {
		return false
	}

	spendHeight := height + 1
	if spendHeight < expiryParams.EnableAtHeight {
		return false
	}

	return spendHeight >= int32(expiryParams.CalculateExpiryKey(u.blockHeight))
}

func (u *utxo) isSpendable(height int32, net *chaincfg.Params) bool {
	if !u.isMature(height) || u.isLocked {
		return false
	}

	return !u.isExpired(height, net)
}

// chainUpdate encapsulates an update to the current main chain. This struct is
// used to sync up the memWallet each time a new block is connected to the main
// chain.
type chainUpdate struct {
	blockHeight  int32
	header       *wire.BlockHeader
	filteredTxns []*btcutil.Tx
	isConnect    bool // True if connect, false if disconnect
}

// A later notification callback may reuse the original header.
func newChainUpdate(height int32, header *wire.BlockHeader) *chainUpdate {
	update := &chainUpdate{blockHeight: height}
	if header != nil {
		copyHeader := *header
		update.header = &copyHeader
	}
	return update
}

// undoEntry is functionally the opposite of a chainUpdate. An undoEntry is
// created for each new block received, then stored in a log in order to
// properly handle block re-orgs.
type undoEntry struct {
	blockHash      *chainhash.Hash
	utxosDestroyed map[wire.OutPoint]*utxo
	utxosCreated   []wire.OutPoint
}

// walletRPC is the portion of the harness connection used for payments.
type walletRPC interface {
	LoadTxFilter(bool, []btcutil.Address, []wire.OutPoint) error
	SendRawTransaction(*wire.MsgTx, bool) (*chainhash.Hash, error)
}

// memWallet is a simple in-memory wallet whose purpose is to provide basic
// wallet functionality to the harness. The wallet uses a hard-coded HD key
// hierarchy which promotes reproducibility between harness test runs.
type memWallet struct {
	coinbaseKey  *btcec.PrivateKey
	coinbaseAddr btcutil.Address

	// hdRoot is the root master private key for the wallet.
	hdRoot *hdkeychain.ExtendedKey

	// hdIndex is the next available key index offset from the hdRoot.
	hdIndex uint32

	// currentHeight is the latest height the wallet is known to be synced
	// to.
	currentHeight int32

	// addrs tracks all addresses belonging to the wallet. The addresses
	// are indexed by their keypath from the hdRoot.
	addrs map[uint32]btcutil.Address

	// utxos is the set of utxos spendable by the wallet.
	utxos map[wire.OutPoint]*utxo

	// reorgJournal is a map storing an undo entry for each new block
	// received. Once a block is disconnected, the undo entry for the
	// particular height is evaluated, thereby rewinding the effect of the
	// disconnected block on the wallet's set of spendable utxos.
	reorgJournal map[int32]*undoEntry

	chainUpdates      []*chainUpdate
	chainUpdateSignal chan struct{}
	chainMtx          sync.Mutex
	chainStarted      bool
	chainStopped      bool
	chainWG           sync.WaitGroup

	net *chaincfg.Params

	rpc walletRPC

	sync.RWMutex
}

// newMemWallet creates and returns a fully initialized instance of the
// memWallet given a particular blockchain's parameters.
func newMemWallet(net *chaincfg.Params, harnessID uint32) (*memWallet, error) {
	// The wallet's final HD seed is: hdSeed || harnessID. This method
	// ensures that each harness instance uses a deterministic root seed
	// based on its harness ID.
	var harnessHDSeed [chainhash.HashSize + 4]byte
	copy(harnessHDSeed[:], hdSeed[:])
	binary.BigEndian.PutUint32(harnessHDSeed[:chainhash.HashSize], harnessID)

	hdRoot, err := hdkeychain.NewMaster(harnessHDSeed[:], net)
	if err != nil {
		return nil, err
	}

	// The first child key from the hd root is reserved as the coinbase
	// generation address.
	coinbaseChild, err := hdRoot.Derive(0)
	if err != nil {
		return nil, err
	}
	coinbaseKey, err := coinbaseChild.ECPrivKey()
	if err != nil {
		return nil, err
	}

	coinbaseAddr, err := keyToAddr(coinbaseKey, net)
	if err != nil {
		return nil, err
	}

	// Track the coinbase generation address to ensure we properly track
	// newly generated bitcoin we can spend.
	addrs := make(map[uint32]btcutil.Address)
	addrs[0] = coinbaseAddr

	return &memWallet{
		net:               net,
		coinbaseKey:       coinbaseKey,
		coinbaseAddr:      coinbaseAddr,
		hdIndex:           1,
		hdRoot:            hdRoot,
		addrs:             addrs,
		utxos:             make(map[wire.OutPoint]*utxo),
		chainUpdateSignal: make(chan struct{}, 1),
		reorgJournal:      make(map[int32]*undoEntry),
	}, nil
}

// Start launches all goroutines required for the wallet to function properly.
func (m *memWallet) Start() {
	m.chainMtx.Lock()
	defer m.chainMtx.Unlock()
	if m.chainStarted || m.chainStopped {
		return
	}
	m.chainStarted = true
	m.chainWG.Add(1)
	go m.chainSyncer()
}

// Stop prevents new callbacks from queuing work and waits for the syncer
// to drain accepted updates. A harness can be torn down before SetUp.
func (m *memWallet) Stop() {
	m.chainMtx.Lock()
	if !m.chainStopped {
		m.chainStopped = true
		close(m.chainUpdateSignal)
		if !m.chainStarted {
			m.chainUpdates = nil
		}
	}
	m.chainMtx.Unlock()
	m.chainWG.Wait()
}

// queueUpdate only needs to wake the syncer once per pending batch. The
// RPC reader must not wait on the wallet lock while a wallet RPC is in flight.
func (m *memWallet) queueUpdate(update *chainUpdate) {
	m.chainMtx.Lock()
	defer m.chainMtx.Unlock()
	if m.chainStopped {
		return
	}
	m.chainUpdates = append(m.chainUpdates, update)
	select {
	case m.chainUpdateSignal <- struct{}{}:
	default:
	}
}

// SyncedHeight returns the height the wallet is known to be synced to.
//
// This function is safe for concurrent access.
func (m *memWallet) SyncedHeight() int32 {
	m.RLock()
	defer m.RUnlock()
	return m.currentHeight
}

// syncedThrough checks the sampled branch even if more notifications
// arrived between the best-block reply and the wallet read.
func (m *memWallet) syncedThrough(height int32, hash *chainhash.Hash) bool {
	m.RLock()
	defer m.RUnlock()
	known := m.blockHashAt(height)
	return height <= m.currentHeight && known != nil && *known == *hash
}

// SetRPCClient saves the passed rpc connection to btcd as the wallet's
// personal rpc connection.
func (m *memWallet) SetRPCClient(rpcClient walletRPC) {
	m.Lock()
	defer m.Unlock()
	m.rpc = rpcClient
}

// IngestBlock is a call-back which is to be triggered each time a new block is
// connected to the main chain. It queues the update for the chain syncer,
// calling the private version in sequential order.
func (m *memWallet) IngestBlock(height int32, header *wire.BlockHeader, filteredTxns []*btcutil.Tx) {
	// The caller's callback can reuse the transaction slice and its
	// contents as soon as we return. The syncer consumes them later.
	txs := make([]*btcutil.Tx, len(filteredTxns))
	for i, tx := range filteredTxns {
		txs[i] = btcutil.NewTx(tx.MsgTx().Copy())
	}
	update := newChainUpdate(height, header)
	update.filteredTxns = txs
	update.isConnect = true
	m.queueUpdate(update)
}

// blockHashAt returns the recorded branch identity under the wallet lock.
// Some in-memory tests deliver updates without headers.
func (m *memWallet) blockHashAt(height int32) *chainhash.Hash {
	if height == 0 && m.net != nil {
		return m.net.GenesisHash
	}
	if entry := m.reorgJournal[height]; entry != nil {
		return entry.blockHash
	}
	return nil
}

// ingestBlock updates the wallet's internal utxo state based on the outputs
// created and destroyed within each block.
func (m *memWallet) ingestBlock(update *chainUpdate) {
	// A repeated connect must not replace the original undo record.
	// Missing intermediate updates also prevent a complete snapshot.
	if update.blockHeight <= m.currentHeight || update.blockHeight != m.currentHeight+1 {
		return
	}
	var blockHash *chainhash.Hash
	if update.header != nil {
		parent := m.blockHashAt(m.currentHeight)
		if parent != nil && *parent != update.header.PrevBlock {
			return
		}
		id := update.header.BlockHash()
		blockHash = &id
	}
	// Update the latest synced height, then process each filtered
	// transaction in the block creating and destroying utxos within
	// the wallet as a result.
	m.currentHeight = update.blockHeight
	undo := &undoEntry{
		blockHash:      blockHash,
		utxosDestroyed: make(map[wire.OutPoint]*utxo),
	}
	for _, tx := range update.filteredTxns {
		mtx := tx.MsgTx()
		isCoinbase := blockchain.IsCoinBaseTx(mtx)
		txHash := mtx.TxHash()
		m.evalOutputs(mtx.TxOut, &txHash, isCoinbase, undo)
		m.evalInputs(mtx.TxIn, undo)
	}

	// Finally, record the undo entry for this block so we can
	// properly update our internal state in response to the block
	// being re-org'd from the main chain.
	m.reorgJournal[update.blockHeight] = undo
}

// chainSyncer is a goroutine dedicated to processing new blocks in order to
// keep the wallet's utxo state up to date.
//
// NOTE: This MUST be run as a goroutine.
func (m *memWallet) chainSyncer() {
	defer m.chainWG.Done()
	for range m.chainUpdateSignal {
		m.chainMtx.Lock()
		updates := m.chainUpdates
		m.chainUpdates = nil
		m.chainMtx.Unlock()

		for _, update := range updates {
			m.Lock()
			if update.isConnect {
				m.ingestBlock(update)
			} else {
				m.unwindBlock(update)
			}
			m.Unlock()
		}
	}
}

// evalOutputs evaluates each of the passed outputs, creating a new matching
// utxo within the wallet if we're able to spend the output.
func (m *memWallet) evalOutputs(outputs []*wire.TxOut, txHash *chainhash.Hash,
	isCoinbase bool, undo *undoEntry) {

	for i, output := range outputs {
		pkScript := output.PkScript

		// This wallet only creates and spends P2PKH outputs. Data
		// outputs can contain the same bytes as a wallet address.
		class, payees, _, err := txscript.ExtractPkScriptAddrs(pkScript, m.net)
		if err != nil || class != txscript.PubKeyHashTy || len(payees) != 1 {
			continue
		}
		for keyIndex, addr := range m.addrs {
			if !bytes.Equal(payees[0].ScriptAddress(), addr.ScriptAddress()) {
				continue
			}

			// If this is a coinbase output, then we mark the
			// maturity height at the proper block height in the
			// future.
			var maturityHeight int32
			if isCoinbase {
				maturityHeight = m.currentHeight + int32(m.net.CoinbaseMaturity)
			}

			op := wire.OutPoint{Hash: *txHash, Index: uint32(i)}
			m.utxos[op] = &utxo{
				value:          btcutil.Amount(output.Value),
				keyIndex:       keyIndex,
				blockHeight:    m.currentHeight,
				maturityHeight: maturityHeight,
				pkScript:       pkScript,
			}
			undo.utxosCreated = append(undo.utxosCreated, op)
			break
		}
	}
}

// evalInputs scans all the passed inputs, destroying any utxos within the
// wallet which are spent by an input.
func (m *memWallet) evalInputs(inputs []*wire.TxIn, undo *undoEntry) {
	for _, txIn := range inputs {
		op := txIn.PreviousOutPoint
		oldUtxo, ok := m.utxos[op]
		if !ok {
			continue
		}

		undo.utxosDestroyed[op] = oldUtxo
		delete(m.utxos, op)
	}
}

// UnwindBlock is a call-back which is to be executed each time a block is
// disconnected from the main chain. It queues the update for the chain syncer,
// calling the private version in sequential order.
func (m *memWallet) UnwindBlock(height int32, header *wire.BlockHeader) {
	m.queueUpdate(newChainUpdate(height, header))
}

// unwindBlock undoes the effect that a particular block had on the wallet's
// internal utxo state.
func (m *memWallet) unwindBlock(update *chainUpdate) {
	undo := m.reorgJournal[update.blockHeight]
	// Only the current tip can be undone. Ignore duplicate disconnects
	// and notifications for blocks outside the wallet's journal.
	if undo == nil || update.blockHeight != m.currentHeight {
		return
	}
	// A delayed disconnect of the old branch can have the same height
	// as its replacement. Only undo the recorded block.
	if undo.blockHash != nil && (update.header == nil || *undo.blockHash != update.header.BlockHash()) {
		return
	}

	// Restore spent outputs first. A parent output spent by a child in
	// this same block appears in both sets and must end up absent.
	maps.Copy(m.utxos, undo.utxosDestroyed)
	for _, utxo := range undo.utxosCreated {
		delete(m.utxos, utxo)
	}

	delete(m.reorgJournal, update.blockHeight)
	m.currentHeight--
}

// newAddress returns a new address from the wallet's hd key chain.  It also
// loads the address into the RPC client's transaction filter to ensure any
// transactions that involve it are delivered via the notifications.
func (m *memWallet) newAddress() (btcutil.Address, error) {
	if m.rpc == nil {
		return nil, fmt.Errorf("wallet RPC client is not connected")
	}

	index := m.hdIndex

	childKey, err := m.hdRoot.Derive(index)
	if err != nil {
		return nil, err
	}
	privKey, err := childKey.ECPrivKey()
	if err != nil {
		return nil, err
	}

	addr, err := keyToAddr(privKey, m.net)
	if err != nil {
		return nil, err
	}

	err = m.rpc.LoadTxFilter(false, []btcutil.Address{addr}, nil)
	if err != nil {
		return nil, err
	}

	m.addrs[index] = addr

	m.hdIndex++

	return addr, nil
}

// NewAddress returns a fresh address spendable by the wallet.
//
// This function is safe for concurrent access.
func (m *memWallet) NewAddress() (btcutil.Address, error) {
	m.Lock()
	defer m.Unlock()

	return m.newAddress()
}

// fundTx attempts to fund a transaction sending amt bitcoin. The coins are
// selected such that the final amount spent pays enough fees as dictated by the
// passed fee rate. The passed fee rate should be expressed in
// satoshis-per-byte. The transaction being funded can optionally include a
// change output indicated by the change boolean.
//
// NOTE: The memWallet's mutex must be held when this function is called.
func (m *memWallet) fundTx(tx *wire.MsgTx, amt btcutil.Amount,
	feeRate btcutil.Amount, change bool) error {

	const (
		// spendSize is the largest number of bytes of a sigScript
		// which spends a p2pkh output: OP_DATA_73 <sig> OP_DATA_33 <pubkey>
		spendSize = 1 + 73 + 1 + 33
	)

	var (
		amtSelected btcutil.Amount
		txSize      int
	)

	for outPoint, utxo := range m.utxos {
		// Skip any outputs that are immature, locked, or expired under
		// the active OBTC rules for the next block.
		if !utxo.isSpendable(m.currentHeight, m.net) {
			continue
		}

		amtSelected += utxo.value

		// Add the selected output to the transaction, updating the
		// current tx size while accounting for the size of the future
		// sigScript.
		tx.AddTxIn(wire.NewTxIn(&outPoint, nil, nil))
		txSize = tx.SerializeSize() + spendSize*len(tx.TxIn)

		// Calculate the fee required for the txn at this point
		// observing the specified fee rate. If we don't have enough
		// coins from he current amount selected to pay the fee, then
		// continue to grab more coins.
		reqFee := btcutil.Amount(txSize) * feeRate
		if amtSelected-reqFee < amt {
			continue
		}

		if !change || amtSelected == amt+reqFee {
			return nil
		}

		// All harness addresses are P2PKH. Size the change output and
		// the output count before allocating another wallet address.
		template, err := txscript.PayToAddrScript(m.coinbaseAddr)
		if err != nil {
			return err
		}
		changeOutput := wire.NewTxOut(0, template)
		n := uint64(len(tx.TxOut))
		extra := changeOutput.SerializeSize() +
			wire.VarIntSerializeSize(n+1) - wire.VarIntSerializeSize(n)
		remainder := amtSelected - amt - reqFee - btcutil.Amount(extra)*feeRate
		changeOutput.Value = int64(remainder)
		if remainder <= 0 || mempool.IsDust(changeOutput, mempool.DefaultMinRelayTxFee) {
			return nil
		}

		addr, err := m.newAddress()
		if err != nil {
			return err
		}
		changeOutput.PkScript, err = txscript.PayToAddrScript(addr)
		if err != nil {
			return err
		}
		tx.AddTxOut(changeOutput)

		return nil
	}

	// If we've reached this point, then coin selection failed due to an
	// insufficient amount of coins.
	return fmt.Errorf("not enough funds for coin selection")
}

// SendOutputs creates, then sends a transaction paying to the specified output
// while observing the passed fee rate. The passed fee rate should be expressed
// in satoshis-per-byte.
func (m *memWallet) SendOutputs(outputs []*wire.TxOut,
	feeRate btcutil.Amount) (*chainhash.Hash, error) {

	return m.sendOutputs(outputs, feeRate, true)
}

// SendOutputsWithoutChange creates and sends a transaction that pays to the
// specified outputs while observing the passed fee rate and ignoring a change
// output. The passed fee rate should be expressed in sat/b.
func (m *memWallet) SendOutputsWithoutChange(outputs []*wire.TxOut,
	feeRate btcutil.Amount) (*chainhash.Hash, error) {

	return m.sendOutputs(outputs, feeRate, false)
}

func (m *memWallet) sendOutputs(outputs []*wire.TxOut, feeRate btcutil.Amount,
	change bool) (*chainhash.Hash, error) {

	m.RLock()
	rpc := m.rpc
	m.RUnlock()
	if rpc == nil {
		return nil, fmt.Errorf("wallet RPC client is not connected")
	}

	tx, err := m.CreateTransaction(outputs, feeRate, change)
	if err != nil {
		return nil, err
	}

	id, err := rpc.SendRawTransaction(tx, true)
	// Release the inputs only when the node explicitly declined the
	// transaction. A lost reply can also follow a successful submission.
	var rpcErr *btcjson.RPCError
	if errors.As(err, &rpcErr) && (rpcErr.Code == btcjson.ErrRPCTxRejected ||
		rpcErr.Code == btcjson.ErrRPCTxError) {
		m.UnlockOutputs(tx.TxIn)
	}
	return id, err
}

// CreateTransaction returns a fully signed transaction paying to the specified
// outputs while observing the desired fee rate. The passed fee rate should be
// expressed in satoshis-per-byte. The transaction being created can optionally
// include a change output indicated by the change boolean.
//
// This function is safe for concurrent access.
func (m *memWallet) CreateTransaction(outputs []*wire.TxOut,
	feeRate btcutil.Amount, change bool) (*wire.MsgTx, error) {

	m.Lock()
	defer m.Unlock()

	tx := wire.NewMsgTx(wire.TxVersion)

	// Tally up the total amount to be sent in order to perform coin
	// selection shortly below.
	var outputAmt btcutil.Amount
	for _, output := range outputs {
		outputAmt += btcutil.Amount(output.Value)
		tx.AddTxOut(output)
	}

	// Attempt to fund the transaction with spendable utxos.
	if err := m.fundTx(tx, outputAmt, feeRate, change); err != nil {
		return nil, err
	}

	// Populate all the selected inputs with valid sigScript for spending.
	// Along the way record all outputs being spent in order to avoid a
	// potential double spend.
	spentOutputs := make([]*utxo, 0, len(tx.TxIn))
	for i, txIn := range tx.TxIn {
		outPoint := txIn.PreviousOutPoint
		utxo := m.utxos[outPoint]

		extendedKey, err := m.hdRoot.Derive(utxo.keyIndex)
		if err != nil {
			return nil, err
		}

		privKeyOld, err := extendedKey.ECPrivKey()
		if err != nil {
			return nil, err
		}

		privKey, _ := btcec.PrivKeyFromBytes(privKeyOld.Serialize())

		sigScript, err := txscript.SignatureScript(tx, i, utxo.pkScript,
			m.signatureHashType(), privKey, true)
		if err != nil {
			return nil, err
		}

		txIn.SignatureScript = sigScript

		spentOutputs = append(spentOutputs, utxo)
	}

	// As these outputs are now being spent by this newly created
	// transaction, mark the outputs are "locked". This action ensures
	// these outputs won't be double spent by any subsequent transactions.
	// These locked outputs can be freed via a call to UnlockOutputs.
	for _, utxo := range spentOutputs {
		utxo.isLocked = true
	}

	return tx, nil
}

// UnlockOutputs unlocks any outputs which were previously locked due to
// being selected to fund a transaction via the CreateTransaction method.
//
// This function is safe for concurrent access.
func (m *memWallet) UnlockOutputs(inputs []*wire.TxIn) {
	m.Lock()
	defer m.Unlock()

	for _, input := range inputs {
		utxo, ok := m.utxos[input.PreviousOutPoint]
		if !ok {
			continue
		}

		utxo.isLocked = false
	}
}

// ConfirmedBalance returns the confirmed balance of the wallet.
//
// This function is safe for concurrent access.
func (m *memWallet) ConfirmedBalance() btcutil.Amount {
	m.RLock()
	defer m.RUnlock()

	var balance btcutil.Amount
	for _, utxo := range m.utxos {
		// Prevent immature, locked, or expired outputs from contributing
		// to the wallet's total confirmed balance.
		if !utxo.isSpendable(m.currentHeight, m.net) {
			continue
		}

		balance += utxo.value
	}

	return balance
}

func (m *memWallet) signatureHashType() txscript.SigHashType {
	hashType := txscript.SigHashAll
	if chaincfg.IsOBTCReplayProtectionActive(m.net, m.currentHeight+1) {
		hashType |= txscript.SigHashOBTCReplayProtection
	}
	return hashType
}

// keyToAddr maps the passed private to corresponding p2pkh address.
func keyToAddr(key *btcec.PrivateKey, net *chaincfg.Params) (btcutil.Address, error) {
	serializedKey := key.PubKey().SerializeCompressed()
	pubKeyAddr, err := btcutil.NewAddressPubKey(serializedKey, net)
	if err != nil {
		return nil, err
	}
	return pubKeyAddr.AddressPubKeyHash(), nil
}
