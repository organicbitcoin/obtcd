// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Serve real serialized blocks through the same HTTP client as the node
// diagnostics. The hook changes one reply at a precise point in the scan.
type diagnosticRPC struct {
	mu        sync.Mutex
	blocks    []*wire.MsgBlock
	calls     map[string]int
	intercept func(string, int, any) any
	page      btcjson.ListExpiringResult
}

func diagnosticRaw(block *wire.MsgBlock) string {
	var buf bytes.Buffer
	if err := block.Serialize(&buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf.Bytes())
}

func diagnosticChild(parent *wire.MsgBlock, nonce uint32, txs ...*wire.MsgTx) *wire.MsgBlock {
	coinbase := wire.NewMsgTx(1)
	coinbase.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex}, []byte{2, byte(nonce), byte(nonce >> 8)}, nil))
	coinbase.AddTxOut(wire.NewTxOut(1000+int64(nonce), []byte{txscript.OP_TRUE}))
	block := &wire.MsgBlock{Header: wire.BlockHeader{Version: 1, PrevBlock: parent.BlockHash(),
		Timestamp: parent.Header.Timestamp.Add(time.Second), Nonce: nonce, Bits: parent.Header.Bits},
		Transactions: append([]*wire.MsgTx{coinbase}, txs...)}
	block.Header.MerkleRoot = blockchain.CalcMerkleRoot(btcutil.NewBlock(block).Transactions(), false)
	return block
}

func (f *diagnosticRPC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Method string
		Params []any
		ID     any
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[request.Method]++
	var result any
	switch request.Method {
	case "getblockchaininfo":
		height := len(f.blocks) - 1
		result = btcjson.GetBlockChainInfoResult{Chain: "obtcregtest", Blocks: int32(height), BestBlockHash: f.blocks[height].BlockHash().String()}
	case "getblockhash":
		n := int(request.Params[0].(float64))
		if n >= 0 && n < len(f.blocks) {
			result = f.blocks[n].BlockHash().String()
		}
	case "getblock":
		for _, b := range f.blocks {
			if b.BlockHash().String() == request.Params[0] {
				result = diagnosticRaw(b)
				break
			}
		}
	case "listexpiring":
		result = f.page
	}
	if f.intercept != nil {
		result = f.intercept(request.Method, f.calls[request.Method], result)
	}
	if result == nil {
		http.Error(w, "missing "+request.Method, 500)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"result": result, "error": nil, "id": request.ID})
}

func (f *diagnosticRPC) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

func (f *diagnosticRPC) change(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func diagnosticsFixture(t *testing.T, height int) (*rpcDevnetDiagnosticsSource, devnetNode, *diagnosticRPC) {
	t.Helper()
	blocks := []*wire.MsgBlock{chaincfg.ObtcRegTestParams.GenesisBlock.Copy()}
	for i := 1; i <= height; i++ {
		blocks = append(blocks, diagnosticChild(blocks[i-1], uint32(i)))
	}
	f := &diagnosticRPC{blocks: blocks, calls: make(map[string]int)}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	cfg := &config{ObtcRegTest: true, NetworkName: "obtcregtest", NoTLS: true, RPCTimeout: 5 * time.Second}
	node := devnetNode{Name: "local", RPCServer: strings.TrimPrefix(srv.URL, "http://")}
	return newRPCDevnetDiagnosticsSource(cfg).(*rpcDevnetDiagnosticsSource), node, f
}

func TestDiagnosticChainCache(t *testing.T) {
	src, node, f := diagnosticsFixture(t, 3)
	params := &chaincfg.ObtcRegTestParams
	state := func() *devnetChainState {
		t.Helper()
		got, err := src.loadChainState(context.Background(), node, params)
		require.NoError(t, err)
		require.Equal(t, got.BestHash, got.Blocks[got.BestHeight].Hash)
		return got
	}
	initial := state()
	require.Len(t, initial.Blocks, 4)
	require.Equal(t, 4, f.count("getblock"))
	require.Same(t, initial, state())
	require.Equal(t, 4, f.count("getblock"))
	f.change(func() {
		f.blocks = append(f.blocks, diagnosticChild(f.blocks[3], 4))
		f.blocks = append(f.blocks, diagnosticChild(f.blocks[4], 5))
	})
	grown := state()
	require.Len(t, initial.Blocks, 4)
	require.Len(t, grown.Blocks, 6)
	require.Equal(t, 6, f.count("getblock"), "only fetch the two new blocks")
	old := wire.OutPoint{Hash: grown.Blocks[5].Txs[0].TxHash()}
	require.NotContains(t, initial.Outputs, old)
	require.Contains(t, grown.Outputs, old)
	f.change(func() {
		f.blocks[4] = diagnosticChild(f.blocks[3], 104)
		f.blocks[5] = diagnosticChild(f.blocks[4], 105)
	})
	fork := state()
	require.NotEqual(t, grown.BestHash, fork.BestHash)
	require.Equal(t, 8, f.count("getblock"))
	require.NotContains(t, fork.Outputs, old)
	require.Contains(t, grown.Outputs, old)
	require.Contains(t, fork.Outputs, wire.OutPoint{Hash: fork.Blocks[5].Txs[0].TxHash()})
	f.change(func() { f.blocks = f.blocks[:4] })
	short := state()
	require.Equal(t, initial.Blocks, short.Blocks)
	require.Equal(t, initial.Outputs, short.Outputs)
	require.Equal(t, 8, f.count("getblock"))
	require.Zero(t, f.count("getblockhash"))
}

func TestDiagnosticChainConsistency(t *testing.T) {
	for _, test := range []string{"network", "negative height", "short hash", "wrong hash", "wrong merkle root", "trailing byte", "invalid hex", "broken link", "changed tip", "bad genesis", "empty block"} {
		t.Run(test, func(t *testing.T) {
			src, node, f := diagnosticsFixture(t, 2)
			f.change(func() {
				if test == "bad genesis" {
					f.blocks[0].Header.Nonce++
					f.blocks[1] = diagnosticChild(f.blocks[0], 1)
					f.blocks[2] = diagnosticChild(f.blocks[1], 2)
				}
				if test == "broken link" {
					f.blocks[2].Header.PrevBlock = chainhash.Hash{1}
				}
				if test == "empty block" {
					f.blocks[2].Transactions = nil
				}
				f.intercept = func(method string, n int, result any) any {
					switch method {
					case "getblockchaininfo":
						info := result.(btcjson.GetBlockChainInfoResult)
						switch test {
						case "network":
							info.Chain = "obtcmainnet"
						case "negative height":
							info.Blocks = -1
						case "short hash":
							info.BestBlockHash = "1"
						case "changed tip":
							if n >= 2 {
								info.BestBlockHash = f.blocks[0].BlockHash().String()
							}
						}
						return info
					case "getblock":
						if n == 1 {
							switch test {
							case "wrong hash":
								return diagnosticRaw(f.blocks[1])
							case "wrong merkle root":
								b := f.blocks[2].Copy()
								b.Transactions[0].TxOut[0].Value++
								return diagnosticRaw(b)
							case "trailing byte":
								return fmt.Sprint(result) + "ff"
							case "invalid hex":
								return "x"
							}
						}
					}
					return result
				}
			})
			got, err := src.LoadReapHistory(context.Background(), node, 2)
			require.Error(t, err)
			require.Nil(t, got)
			require.Empty(t, src.cache)
		})
	}
}

func TestDiagnosticCacheCancellation(t *testing.T) {
	src, node, f := diagnosticsFixture(t, 3)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.change(func() {
		f.intercept = func(method string, n int, result any) any {
			if method == "getblock" && n == 2 {
				cancel()
			}
			return result
		}
	})
	_, err := src.LoadReapHistory(ctx, node, 4)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, src.cache)
	f.change(func() { f.intercept = nil })
	r, err := src.LoadReapHistory(context.Background(), node, 500)
	require.NoError(t, err)
	require.Equal(t, 200, r.BlocksRequested)
	require.Equal(t, 4, r.BlocksInspected)
	require.Equal(t, int64(0), r.Blocks[0].Height)
	r, err = src.LoadReapHistory(context.Background(), node, 0)
	require.NoError(t, err)
	require.Equal(t, 1, r.BlocksInspected)
	require.Equal(t, int64(3), r.Blocks[0].Height)
}

func TestDiagnosticCanceledCacheHit(t *testing.T) {
	src, node, f := diagnosticsFixture(t, 3)
	params := &chaincfg.ObtcRegTestParams
	cached, err := src.loadChainState(context.Background(), node, params)
	require.NoError(t, err)
	caller, err := newJSONRPCCallerForEndpoint(src.cfg, node.RPCServer)
	require.NoError(t, err)
	defer caller.httpClient.CloseIdleConnections()
	tip := diagnosticTip{height: cached.BestHeight, hash: cached.BestHash}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := src.stateAtTip(ctx, caller, params, tip)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, got)
	got, err = src.stateAtTip(context.Background(), caller, params, tip)
	require.NoError(t, err)
	require.Same(t, cached, got)
	require.Equal(t, 4, f.count("getblock"))
}

func TestDiagnosticNetwork(t *testing.T) {
	for _, p := range []*chaincfg.Params{&chaincfg.ObtcMainNetParams, &chaincfg.ObtcMainNet72hParams, &chaincfg.ObtcRegTestParams, &chaincfg.ObtcTestNetParams} {
		t.Run(p.Name, func(t *testing.T) {
			got, err := diagnosticsNetworkParams(&config{NetworkName: p.Name})
			require.NoError(t, err)
			require.Same(t, p, got)
		})
	}
	got, err := diagnosticsNetworkParams(&config{})
	require.NoError(t, err)
	require.Same(t, &chaincfg.ObtcMainNetParams, got)
	for _, cfg := range []*config{nil, {NetworkName: "unknown"}, {ObtcRegTest: true, ObtcTestNet: true, NetworkName: "obtcregtest"}, {ObtcRegTest: true, NetworkName: "obtctestnet"}} {
		_, err = diagnosticsNetworkParams(cfg)
		require.Error(t, err)
	}
}

func TestDiagnosticConcurrentReaders(t *testing.T) {
	src, node, f := diagnosticsFixture(t, 4)
	const readers = 8
	read := func(want string) {
		t.Helper()
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range readers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				report, err := src.LoadReapHistory(context.Background(), node, 1)
				if err != nil {
					t.Errorf("load history: %v", err)
					return
				}
				if len(report.Blocks) != 1 || report.Blocks[0].Hash != want {
					t.Errorf("inconsistent chain ending at %s", want)
				}
			}()
		}
		close(start)
		wg.Wait()
	}
	var hash string
	f.change(func() { hash = f.blocks[4].BlockHash().String() })
	read(hash)
	f.change(func() {
		f.blocks[4] = diagnosticChild(f.blocks[3], 99)
		hash = f.blocks[4].BlockHash().String()
	})
	read(hash)
	calls := f.count("getblock")
	read(hash)
	require.Equal(t, calls, f.count("getblock"))
}

func TestDiagnosticReplyCancellation(t *testing.T) {
	genesis := chaincfg.ObtcRegTestParams.GenesisBlock
	id := genesis.BlockHash().String()
	ref := blockRef{hash: id, height: 0}
	for _, test := range []struct {
		name, method string
		reply        any
		read         func(context.Context, rpcCaller) error
	}{
		{"best", "getbestblockhash", id, func(ctx context.Context, rpc rpcCaller) error {
			_, err := resolveBlock(ctx, rpc, "", "")
			return err
		}},
		{"height", "getblockhash", id, func(ctx context.Context, rpc rpcCaller) error {
			_, err := resolveBlock(ctx, rpc, "0", "")
			return err
		}},
		{"verbose", "getblock", map[string]any{"height": 0, "hash": id}, func(ctx context.Context, rpc rpcCaller) error {
			_, _, err := fetchVerboseBlock(ctx, rpc, ref)
			return err
		}},
		{"raw", "getblock", diagnosticRaw(genesis), func(ctx context.Context, rpc rpcCaller) error {
			_, err := fetchRawBlock(ctx, rpc, id)
			return err
		}},
		{"expiry", "listexpiring", btcjson.ListExpiringResult{ExpiringUTXOs: []btcjson.ExpiringUTXOResult{}}, func(ctx context.Context, rpc rpcCaller) error {
			_, err := fetchExpiryPage(ctx, rpc, 0, 0, 1)
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f := &fakeRPCCaller{results: map[string]any{test.method: test.reply}}
			rpc := &cancelStatusReply{rpcCaller: f, at: 1, cancel: cancel}
			require.ErrorIs(t, test.read(ctx, rpc), context.Canceled)
			require.ErrorIs(t, test.read(ctx, rpc), context.Canceled)
			require.Equal(t, []string{test.method}, rpc.calls)
			require.NoError(t, test.read(context.Background(), rpc))
		})
	}
}
