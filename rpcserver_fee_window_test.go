// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestEstimateFeeRPCWindow(t *testing.T) {
	const limit = mempool.MaxEstimateFeeTarget
	estimator := mempool.NewFeeEstimator(2, 2)
	s := &rpcServer{cfg: rpcserverConfig{FeeEstimator: estimator}}
	call := func(t *testing.T, version btcjson.RPCVersion, params string) btcjson.Response {
		t.Helper()
		body := fmt.Sprintf(`{"jsonrpc":"%s","id":"fee","method":"estimatefee","params":[%s]}`, version, params)
		var req btcjson.Request
		require.NoError(t, json.Unmarshal([]byte(body), &req))
		var response btcjson.Response
		require.NoError(t, json.Unmarshal(s.processRequest(&req, false, nil), &response))
		require.Equal(t, version, response.Jsonrpc)
		require.NotNil(t, response.ID)
		require.Equal(t, "fee", *response.ID)
		return response
	}
	checkRate := func(t *testing.T, version btcjson.RPCVersion, depth, satPerVB int) {
		t.Helper()
		response := call(t, version, fmt.Sprint(depth))
		require.Nil(t, response.Error)
		var rate float64
		require.NoError(t, json.Unmarshal(response.Result, &rate))
		require.InDelta(t, float64(satPerVB)*1e-5, rate, 1e-14, "target %d", depth)
	}
	seed := btcutil.NewBlock(wire.NewMsgBlock(&wire.BlockHeader{}))
	seed.SetHeight(0)
	require.NoError(t, estimator.RegisterBlock(seed))
	early := call(t, btcjson.RpcVersion2, "1")
	require.NotNil(t, early.Error)
	require.Equal(t, btcjson.ErrRPCMisc, early.Error.Code)

	// One transaction per depth with strictly decreasing sat/vB rates.
	// Include witness data so using serialized bytes gives a different result.
	txs := make([]*wire.MsgTx, limit)
	for i := range txs {
		tx := wire.NewMsgTx(2)
		tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: uint32(i)}, nil,
			wire.TxWitness{make([]byte, 72+i)}))
		tx.AddTxOut(wire.NewTxOut(1000, []byte{0x51}))
		vsize := (3*tx.SerializeSizeStripped() + tx.SerializeSize() + 3) / 4
		require.Less(t, vsize, tx.SerializeSize())
		estimator.ObserveTransaction(&mempool.TxDesc{TxDesc: mining.TxDesc{
			Tx: btcutil.NewTx(tx), Height: 0, Fee: int64((limit - i) * vsize),
		}})
		txs[i] = tx
	}
	var tip *btcutil.Block
	for i, tx := range txs {
		tip = btcutil.NewBlock(&wire.MsgBlock{Header: wire.BlockHeader{Nonce: uint32(i + 1)}, Transactions: []*wire.MsgTx{tx}})
		tip.SetHeight(int32(i + 1))
		require.NoError(t, estimator.RegisterBlock(tip))
	}
	for _, version := range []btcjson.RPCVersion{btcjson.RpcVersion1, btcjson.RpcVersion2} {
		t.Run(string(version), func(t *testing.T) {
			for d := 1; d <= limit; d++ {
				checkRate(t, version, d, limit+1-d)
			}
			for _, params := range []string{"0", "-1", fmt.Sprint(limit + 1), "4294967297"} {
				reply := call(t, version, params)
				require.NotNil(t, reply.Error)
				require.Equal(t, btcjson.ErrRPCInvalidParameter, reply.Error.Code, params)
			}
			for _, params := range []string{"", "1,2", "1.5", `"one"`} {
				reply := call(t, version, params)
				require.NotNil(t, reply.Error)
				require.Equal(t, btcjson.ErrRPCInvalidParams.Code, reply.Error.Code, params)
			}
		})
	}

	// Keep serving requests on the same server as the estimator changes.
	restored, err := mempool.RestoreFeeEstimator(estimator.Save())
	require.NoError(t, err)
	s.cfg.FeeEstimator = restored
	checkRate(t, btcjson.RpcVersion2, limit, 1)
	require.NoError(t, restored.Rollback(tip.Hash()))
	checkRate(t, btcjson.RpcVersion2, limit, 2)
	require.NoError(t, restored.RegisterBlock(tip))
	checkRate(t, btcjson.RpcVersion2, limit, 1)
	restored.Reset(nil)
	unavailable := call(t, btcjson.RpcVersion2, "1")
	require.NotNil(t, unavailable.Error)
	require.Equal(t, btcjson.ErrRPCMisc, unavailable.Error.Code)
}
