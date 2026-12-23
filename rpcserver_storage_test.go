// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"fmt"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// A client can retry a database failure. An absent block is a different
// result, even if opening the read transaction itself failed.
func TestGetBlockStorageErrors(t *testing.T) {
	s, db := newRescanViewRPC(t, 2)
	tip := s.cfg.Chain.BestSnapshot().Hash
	missing := database.Error{ErrorCode: database.ErrBlockNotFound, Description: "no row"}
	failed := errors.New("temporary block read error")
	for _, v := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(v), func(t *testing.T) {
			cmd := btcjson.NewGetBlockCmd(tip.String(), &v)
			expected, err := handleGetBlock(s, cmd, nil)
			require.NoError(t, err)
			require.NotNil(t, expected)
			for _, tc := range []struct {
				name    string
				failure error
				code    btcjson.RPCErrorCode
			}{
				{"open", failed, btcjson.ErrRPCDatabase},
				{"corruption", database.Error{ErrorCode: database.ErrCorruption}, btcjson.ErrRPCDatabase},
				{"incomplete", errors.Join(missing, failed), btcjson.ErrRPCDatabase},
				{"wrapped", fmt.Errorf("fetch: %w", missing), btcjson.ErrRPCBlockNotFound},
				{"pointer", &missing, btcjson.ErrRPCBlockNotFound},
			} {
				t.Run(tc.name, func(t *testing.T) {
					db.fail = tc.failure
					got, err := handleGetBlock(s, cmd, nil)
					require.Nil(t, got)
					requireQueryCode(t, err, tc.code)
					require.Nil(t, db.fail)
					got, err = handleGetBlock(s, cmd, nil)
					require.NoError(t, err)
					require.Equal(t, expected, got)
				})
			}
			s.cfg.DB = failedFilterView{db}
			got, err := handleGetBlock(s, cmd, nil)
			s.cfg.DB = db
			require.Nil(t, got)
			requireQueryCode(t, err, btcjson.ErrRPCDatabase)
			_, err = handleGetBlock(s, btcjson.NewGetBlockCmd((chainhash.Hash{0xab}).String(), &v), nil)
			requireQueryCode(t, err, btcjson.ErrRPCBlockNotFound)
		})
	}
}

func TestGetTxOutStorageErrors(t *testing.T) {
	s, db := newRescanViewRPC(t, 2)
	first, err := s.cfg.Chain.BlockByHeight(1)
	require.NoError(t, err)
	op := first.Transactions()[0].Hash()
	noPool := false
	for _, vout := range []uint32{0, 1} {
		t.Run(fmt.Sprint(vout), func(t *testing.T) {
			cmd := btcjson.NewGetTxOutCmd(op.String(), vout, &noPool)
			want, err := handleGetTxOut(s, cmd, nil)
			require.NoError(t, err)
			if vout == 0 {
				require.NotNil(t, want)
			} else {
				require.Nil(t, want)
			}
			require.NoError(t, s.cfg.Chain.FlushUtxoCache(blockchain.FlushRequired))
			for _, failure := range []error{errors.New("temporary read failure"), database.Error{ErrorCode: database.ErrCorruption}} {
				db.fail = failure
				got, err := handleGetTxOut(s, cmd, nil)
				require.Nil(t, db.fail)
				require.Nil(t, got)
				requireQueryCode(t, err, btcjson.ErrRPCDatabase)
			}
			got, err := handleGetTxOut(s, cmd, nil)
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

type indexedReadDB struct {
	database.DB
	failure error
}

type indexedReadTx struct {
	database.Tx
	failure error
}

func (db indexedReadDB) View(fn func(database.Tx) error) error {
	return db.DB.View(func(tx database.Tx) error {
		return fn(indexedReadTx{tx, db.failure})
	})
}

func (tx indexedReadTx) FetchBlockRegion(r *database.BlockRegion) ([]byte, error) {
	return nil, tx.failure
}

func (tx indexedReadTx) FetchBlockRegions(rs []database.BlockRegion) ([][]byte, error) {
	return nil, tx.failure
}

// The index found a transaction before consulting the block file.
// A missing backing block is not evidence that the transaction is absent.
func TestIndexedTransactionReadFailure(t *testing.T) {
	s, addrs, txs := indexedQueryTransactions(t)
	db := s.cfg.DB
	good := s.cfg.TxIndex
	for _, v := range []int{0, 1} {
		get := btcjson.NewGetRawTransactionCmd(txs[0].Hash().String(), &v)
		search := &btcjson.SearchRawTransactionsCmd{Address: addrs[0], Verbose: &v}
		for _, cmd := range []struct {
			name string
			call func() (interface{}, error)
		}{
			{"getrawtransaction", func() (interface{}, error) { return handleGetRawTransaction(s, get, nil) }},
			{"searchrawtransactions", func() (interface{}, error) { return handleSearchRawTransactions(s, search, nil) }},
		} {
			t.Run(fmt.Sprintf("%s/%d", cmd.name, v), func(t *testing.T) {
				want, err := cmd.call()
				require.NoError(t, err)
				require.NotEmpty(t, want)
				for _, bad := range []database.DB{
					indexedReadDB{db, database.Error{ErrorCode: database.ErrBlockNotFound, Description: "missing indexed block"}},
					indexedReadDB{db, errors.New("temporary region read failure")},
					failedFilterView{db},
				} {
					s.cfg.DB, s.cfg.TxIndex = bad, indexers.NewTxIndex(bad)
					got, err := cmd.call()
					s.cfg.DB, s.cfg.TxIndex = db, good
					require.Nil(t, got)
					requireQueryCode(t, err, btcjson.ErrRPCDatabase)
					got, err = cmd.call()
					require.NoError(t, err)
					require.Equal(t, want, got)
				}
			})
		}
		// An actual miss never reaches the failing region read.
		s.cfg.TxIndex = indexers.NewTxIndex(indexedReadDB{db, errors.New("unexpected read")})
		get.Txid = (chainhash.Hash{0xba}).String()
		_, err := handleGetRawTransaction(s, get, nil)
		s.cfg.TxIndex = good
		requireQueryCode(t, err, btcjson.ErrRPCNoTxInfo)
	}
}

func TestSubmitBlockStorageRetry(t *testing.T) {
	block := generatePeerBlock(t)
	data, err := messageToHex(block)
	require.NoError(t, err)
	cmd := btcjson.NewSubmitBlockCmd(data, nil)
	db := &failNextUpdateDB{DB: startupDB(t), err: database.Error{
		ErrorCode: database.ErrDriverSpecific, Description: "temporary block storage failure",
	}}
	cfg.DisableListen = true
	s, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
	require.NoError(t, err)
	s.Start()
	t.Cleanup(func() { require.NoError(t, s.Stop()); s.WaitForShutdown() })
	require.Zero(t, s.ConnectedCount())
	submit := func() (interface{}, error) { return handleSubmitBlock(s.rpcServer, cmd, nil) }

	db.fail.Store(true)
	got, err := submit()
	require.False(t, db.fail.Load())
	require.Equal(t, *activeNetParams.GenesisHash, s.chain.BestSnapshot().Hash)
	requireQueryCode(t, err, btcjson.ErrRPCDatabase)
	require.Nil(t, got)
	got, err = submit()
	require.NoError(t, err)
	require.Nil(t, got)
	require.Equal(t, block.BlockHash(), s.chain.BestSnapshot().Hash)

	// Preserve the established reply for an actual rule rejection.
	got, err = submit()
	require.NoError(t, err)
	require.Contains(t, got, "rejected:")
	require.NoError(t, s.Stop())
	got, err = submit()
	requireQueryCode(t, err, btcjson.ErrRPCVerify)
	require.Nil(t, got)
}

func TestSendRawTransactionStorageRetry(t *testing.T) {
	s, db := newRescanViewRPC(t, int32(chaincfg.ObtcRegTestParams.CoinbaseMaturity))
	pool := attachRPCPool(s)
	cm := &capturePoolRelay{}
	s.cfg.ConnMgr = cm
	notifications := make(chan interface{}, 8)
	s.ntfnMgr = &wsNotificationManager{queueNotification: notifications}
	s.gbtValueState = newGbtWorkState(s.cfg.TimeSource)
	s.gbtTxnState = newGbtWorkState(s.cfg.TimeSource)
	first, err := s.cfg.Chain.BlockByHeight(1)
	require.NoError(t, err)
	funding := first.Transactions()[0]
	tx := wire.NewMsgTx(1)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: *funding.Hash()}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(funding.MsgTx().TxOut[0].Value-1000, []byte{txscript.OP_TRUE}))
	tx.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))
	raw, err := messageToHex(tx)
	require.NoError(t, err)
	cmd := &btcjson.SendRawTransactionCmd{HexTx: raw}
	preview := btcjson.NewTestMempoolAcceptCmd([]string{raw}, 0)
	require.NoError(t, s.cfg.Chain.FlushUtxoCache(blockchain.FlushRequired))
	for _, tc := range []struct {
		cause error
		code  btcjson.RPCErrorCode
	}{
		{fmt.Errorf("read output: %w", &database.Error{ErrorCode: database.ErrDriverSpecific, Description: "unavailable"}), btcjson.ErrRPCDatabase},
		{fmt.Errorf("disk full: %w", syscall.ENOSPC), btcjson.ErrRPCDatabase},
		{errors.Join(mempool.RuleError{Err: mempool.TxRuleError{Description: "duplicate"}},
			database.Error{ErrorCode: database.ErrDriverSpecific, Description: "failed to close view"}), btcjson.ErrRPCDatabase},
		{errors.Join(mempool.RuleError{Err: mempool.TxRuleError{Description: "duplicate"}},
			blockchain.ErrInterruptRequested), btcjson.ErrRPCVerify},
		{errors.New("temporary failure"), btcjson.ErrRPCVerify},
	} {
		db.fail = tc.cause
		decision, err := handleTestMempoolAccept(s, preview, nil)
		require.Nil(t, db.fail)
		require.Nil(t, decision)
		requireQueryCode(t, err, tc.code)
		db.fail = tc.cause
		got, err := handleSendRawTransaction(s, cmd, nil)
		require.Nil(t, db.fail)
		require.Nil(t, got)
		requireQueryCode(t, err, tc.code)
		require.NotContains(t, err.Error(), "rejected")
		require.True(t, pool.IsEmpty())
		require.Empty(t, cm.sent)
		require.Empty(t, cm.replay)
		require.Empty(t, notifications)
	}
	decision, err := handleTestMempoolAccept(s, preview, nil)
	require.NoError(t, err)
	require.True(t, decision.([]*btcjson.TestMempoolAcceptResult)[0].Allowed)
	require.True(t, pool.IsEmpty())
	got, err := handleSendRawTransaction(s, cmd, nil)
	require.NoError(t, err)
	require.Equal(t, tx.TxHash().String(), got)
	require.Len(t, cm.sent, 1)
	require.Len(t, cm.replay, 1)
	require.Len(t, notifications, 1)
}

func TestMempoolPreviewStorageFailureAfterResult(t *testing.T) {
	mm := &mempool.MockTxMempool{}
	mm.Test(t)
	s := &rpcServer{cfg: rpcserverConfig{TxMemPool: mm}}
	cmd := btcjson.NewTestMempoolAcceptCmd([]string{txHex1, txHex2, txHex3}, 0)
	mm.On("CheckMempoolAcceptance", mock.Anything).Return(
		&mempool.MempoolAcceptResult{TxFee: 1000, TxSize: 180}, nil).Once()
	mm.On("CheckMempoolAcceptance", mock.Anything).Return(nil,
		database.Error{ErrorCode: database.ErrCorruption, Description: "unreadable UTXO"}).Once()
	got, err := handleTestMempoolAccept(s, cmd, nil)
	require.Nil(t, got)
	requireQueryCode(t, err, btcjson.ErrRPCDatabase)
	mm.AssertExpectations(t)
}

func TestSubmitBlockCombinedFailure(t *testing.T) {
	// Processing ready descendants can report more than one result. A
	// concurrent local failure must remain visible regardless of order.
	rule := blockchain.RuleError{ErrorCode: blockchain.ErrDuplicateBlock, Description: "duplicate"}
	db := database.Error{ErrorCode: database.ErrDriverSpecific, Description: "could not write index"}
	raw, err := messageToHex(chaincfg.ObtcRegTestParams.GenesisBlock)
	require.NoError(t, err)
	cmd := btcjson.NewSubmitBlockCmd(raw, nil)
	capture := &captureSubmission{}
	s := &rpcServer{cfg: rpcserverConfig{SyncMgr: capture}}
	for _, cause := range []error{
		errors.Join(rule, db),
		fmt.Errorf("process blocks: %w", errors.Join(&db, rule)),
		errors.Join(rule, syscall.ENOSPC),
	} {
		capture.err = cause
		got, err := handleSubmitBlock(s, cmd, nil)
		requireQueryCode(t, err, btcjson.ErrRPCDatabase)
		require.Nil(t, got)
	}
	for _, cause := range []error{
		errors.Join(rule, blockchain.ErrInterruptRequested),
		fmt.Errorf("process blocks: %w", errors.Join(errors.New("index not ready"), rule)),
	} {
		capture.err = cause
		got, err := handleSubmitBlock(s, cmd, nil)
		requireQueryCode(t, err, btcjson.ErrRPCVerify)
		require.Nil(t, got)
	}
	capture.err = fmt.Errorf("process block: %w", rule)
	got, err := handleSubmitBlock(s, cmd, nil)
	require.NoError(t, err)
	require.Equal(t, "rejected: duplicate", got)
}

func TestRPCBranchStorageRetry(t *testing.T) {
	db := &failNextUpdateDB{DB: startupDB(t), err: database.Error{
		ErrorCode: database.ErrDriverSpecific, Description: "interrupted branch write",
	}}
	s := startBranchServer(t, db)
	tip := generateRestartBlocks(t, s, 2)
	first, err := s.chain.BlockHashByHeight(1)
	require.NoError(t, err)
	for _, change := range []struct {
		event blockchain.NotificationType
		apply func() (interface{}, error)
		want  chainhash.Hash
	}{
		{blockchain.NTBlockDisconnected, func() (interface{}, error) {
			return handleInvalidateBlock(s.rpcServer, btcjson.NewInvalidateBlockCmd(first.String()), nil)
		}, *activeNetParams.GenesisHash},
		{blockchain.NTBlockConnected, func() (interface{}, error) {
			return handleReconsiderBlock(s.rpcServer, btcjson.NewReconsiderBlockCmd(first.String()), nil)
		}, *tip.Hash()},
	} {
		// Interrupt the second write after the first block committed.
		sub := s.chain.SubscribeWithCancel(func(n *blockchain.Notification) {
			if n.Type == change.event && s.chain.BestSnapshot().Height == 1 {
				db.fail.Store(true)
			}
		})
		got, err := change.apply()
		<-sub.Cancel()
		require.Nil(t, got)
		require.False(t, db.fail.Load())
		require.Equal(t, *first, s.chain.BestSnapshot().Hash)
		requireQueryCode(t, err, btcjson.ErrRPCDatabase)
		got, err = change.apply()
		require.NoError(t, err)
		require.Nil(t, got)
		require.Equal(t, change.want, s.chain.BestSnapshot().Hash)
	}
}

type failNextViewDB struct {
	database.DB
	fail  atomic.Bool
	cause error
}

func (db *failNextViewDB) View(fn func(database.Tx) error) error {
	if db.fail.CompareAndSwap(true, false) {
		return db.cause
	}
	return db.DB.View(fn)
}

// A local submission loads transaction inputs without passing through
// the sync manager. Distinguish temporary errors from storage loss.
func TestRPCTransactionStorageShutdown(t *testing.T) {
	db := &failNextViewDB{DB: startupDB(t), cause: database.Error{ErrorCode: database.ErrCorruption, Description: "unreadable UTXO"}}
	cfg.RelayNonStd = true
	s, _, wait := runStorageTestNode(t, db)
	block := generateRestartBlocks(t, s, 1)
	tx := wire.NewMsgTx(1)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: *block.Transactions()[0].Hash()}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(1000, []byte{txscript.OP_TRUE}))
	tx.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))
	raw, err := messageToHex(tx)
	require.NoError(t, err)
	require.NoError(t, s.chain.FlushUtxoCache(blockchain.FlushRequired))
	cmd := &btcjson.SendRawTransactionCmd{HexTx: raw}
	db.fail.Store(true)
	got, err := handleSendRawTransaction(s.rpcServer, cmd, nil)
	require.Nil(t, got)
	requireQueryCode(t, err, btcjson.ErrRPCDatabase)
	require.False(t, db.fail.Load())
	require.ErrorIs(t, wait(), db.cause)
	require.True(t, s.txMemPool.IsEmpty())

	// A second handler that was already queued must not submit once
	// a terminal error has been reported.
	db.fail.Store(true)
	got, err = handleSendRawTransaction(s.rpcServer, cmd, nil)
	require.Nil(t, got)
	requireQueryCode(t, err, btcjson.ErrRPCDatabase)
	require.True(t, db.fail.Load())
}

func TestRPCStorageFailureBeforeStop(t *testing.T) {
	s := &rpcServer{storageFailed: make(chan struct{})}
	s.recordStorageFailure(database.Error{ErrorCode: database.ErrDriverSpecific})
	require.NoError(t, s.storageFailure())
	s.recordStorageFailure(fmt.Errorf("disk full: %w", syscall.ENOSPC))
	s.recordStorageFailure(syscall.EDQUOT)
	err := s.changeBranch(nil, func(*chainhash.Hash) error {
		t.Fatal("attempted another write after storage failure")
		return nil
	})
	requireQueryCode(t, err, btcjson.ErrRPCDatabase)
	require.ErrorIs(t, s.waitForRequests(), syscall.ENOSPC)
}

func TestRPCPruneReadRetry(t *testing.T) {
	db := &failNextViewDB{DB: startupDB(t), cause: database.Error{ErrorCode: database.ErrDriverSpecific, Description: "temporary prune read failure"}}
	cfg.Prune = 1536
	s := startBranchServer(t, db)
	db.fail.Store(true)
	client := make(chan struct{})
	close(client)
	cancelled, err := handleGetBlockChainInfo(s.rpcServer, nil, client)
	require.ErrorIs(t, err, ErrClientQuit)
	require.Nil(t, cancelled)
	require.True(t, db.fail.Load(), "cancelled status query opened a read transaction")
	info, err := handleGetBlockChainInfo(s.rpcServer, nil, nil)
	require.Nil(t, info)
	requireQueryCode(t, err, btcjson.ErrRPCDatabase)
	require.False(t, db.fail.Load())
	info, err = handleGetBlockChainInfo(s.rpcServer, nil, nil)
	require.NoError(t, err)
	status := info.(*btcjson.GetBlockChainInfoResult)
	require.True(t, status.Pruned)
	require.Zero(t, status.PruneHeight)
}

func TestGetBlockInterruptedRead(t *testing.T) {
	s, db := newRescanViewRPC(t, 2)
	tip := s.cfg.Chain.BestSnapshot().Hash
	for _, v := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(v), func(t *testing.T) {
			cmd := btcjson.NewGetBlockCmd(tip.String(), &v)
			s.quit = make(chan int)
			// Stop inside FetchBlock, before any response encoding.
			stop := make(chan struct{}, 1)
			s.cfg.DB = &verifyReadDB{DB: db, onRead: func() { stop <- struct{}{} }}
			got, err := handleGetBlock(s, cmd, stop)
			require.ErrorIs(t, err, ErrClientQuit)
			require.Nil(t, got)
			s.cfg.DB = db
			client := make(chan struct{})
			db.after = func() { close(client) }
			got, err = handleGetBlock(s, cmd, client)
			require.ErrorIs(t, err, ErrClientQuit)
			require.Nil(t, got)
			db.after = func() { t.Fatal("opened another block read after client disconnect") }
			got, err = handleGetBlock(s, cmd, client)
			require.ErrorIs(t, err, ErrClientQuit)
			require.Nil(t, got)
			db.after = func() { close(s.quit) }
			got, err = handleGetBlock(s, cmd, nil)
			require.ErrorIs(t, err, ErrClientQuit)
			require.Nil(t, got)
			s.quit = make(chan int)
			got, err = handleGetBlock(s, cmd, nil)
			require.NoError(t, err)
			require.NotNil(t, got)
		})
	}
}
