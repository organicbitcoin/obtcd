// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func walletPayment(t *testing.T, w *wallet, prev wire.OutPoint, value int64) *wire.MsgTx {
	t.Helper()
	address, err := w.km.miningAddress()
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(address)
	require.NoError(t, err)
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&prev, nil, nil))
	tx.AddTxOut(wire.NewTxOut(value, script))
	return tx
}

func TestMempoolWalletOrder(t *testing.T) {
	for _, order := range [][]int{{0, 1, 2}, {2, 1, 0}, {1, 0, 2}, {0, 2, 1}, {2, 0, 1}, {1, 2, 0}} {
		w := newTestWallet(t)
		addConfirmedUTXO(t, w, 0, 100000, 1)
		initial := wire.OutPoint{Hash: chainhash.Hash{1}}
		parent := walletPayment(t, w, initial, 90000)
		child := walletPayment(t, w, wire.OutPoint{Hash: parent.TxHash()}, 80000)
		last := walletPayment(t, w, wire.OutPoint{Hash: child.TxHash()}, 70000)
		txs := []*wire.MsgTx{parent, child, last}
		for _, i := range order {
			w.applyBroadcast(txs[i])
		}
		require.Empty(t, w.confirmed)
		require.Len(t, w.pending, 1, "mempool enumeration order %v", order)
		require.Contains(t, w.pending, wire.OutPoint{Hash: last.TxHash()})
	}
}

// snapshotServer serves a short, synthetic OBTC branch with a payment and
// two unconfirmed descendants. No transaction is submitted to a node.
func snapshotServer(t *testing.T, w *wallet, fault string) (string, *atomic.Int32) {
	t.Helper()
	payment := walletPayment(t, w, wire.OutPoint{Hash: chainhash.Hash{44}}, 120000)
	parent := walletPayment(t, w, wire.OutPoint{Hash: payment.TxHash()}, 110000)
	child := walletPayment(t, w, wire.OutPoint{Hash: parent.TxHash()}, 100000)
	genesis := w.km.net.GenesisBlock
	block := &wire.MsgBlock{Header: wire.BlockHeader{
		PrevBlock: genesis.BlockHash(), MerkleRoot: payment.TxHash(),
		Timestamp: time.Unix(1, 0),
	}, Transactions: []*wire.MsgTx{payment}}
	if fault == "parent" {
		block.Header.PrevBlock[0] ^= 1
	}
	tip := block.BlockHash()
	extension := &wire.MsgBlock{Header: wire.BlockHeader{
		PrevBlock: tip, Timestamp: time.Unix(2, 0),
	}}
	// Even a block without new payments includes its coinbase.
	if fault != "empty extension" {
		reward := genesis.Transactions[0].Copy()
		reward.TxIn[0].SignatureScript = []byte{1, 2}
		extension.Header.MerkleRoot = reward.TxHash()
		require.NoError(t, extension.AddTransaction(reward))
	}
	nextTip := extension.BlockHash()
	encode := func(item interface{ Serialize(io.Writer) error }) string {
		var buf bytes.Buffer
		require.NoError(t, item.Serialize(&buf))
		return hex.EncodeToString(buf.Bytes())
	}
	blocks := map[string]string{
		tip.String(): encode(block), genesis.BlockHash().String(): encode(genesis),
		nextTip.String(): encode(extension),
	}
	txs := map[string]string{
		parent.TxHash().String(): encode(parent),
		child.TxHash().String():  encode(child),
	}
	var tips, mempoolReads, firstBlockReads atomic.Int32
	network := w.km.net.Net
	handler := func(r *btcjson.Request) (interface{}, error) {
		if r.Method == fault {
			return nil, fmt.Errorf("unavailable %s", r.Method)
		}
		switch r.Method {
		case "getcurrentnet":
			if fault == "network" {
				return chaincfg.SimNetParams.Net, nil
			}
			return network, nil
		case "getbestblock":
			n := tips.Add(1)
			hash := tip
			if fault == "negative" {
				return btcjson.GetBestBlockResult{Hash: tip.String(), Height: -1}, nil
			}
			if (fault == "growth" || fault == "empty extension") && n >= 2 {
				return btcjson.GetBestBlockResult{Hash: nextTip.String(), Height: 2}, nil
			}
			if fault == "recheck" && n == 2 {
				return nil, fmt.Errorf("unavailable tip")
			}
			if (fault == "moving" && n%2 == 0) || (fault == "once" && n == 2) {
				hash[0] ^= 1
			}
			return btcjson.GetBestBlockResult{Hash: hash.String(), Height: 1}, nil
		case "getblockhash":
			if string(r.Params[0]) == "2" {
				return nextTip.String(), nil
			}
			return tip.String(), nil
		case "getblock", "getrawtransaction":
			var id string
			if err := json.Unmarshal(r.Params[0], &id); err != nil {
				return nil, err
			}
			if r.Method == "getblock" {
				if fault == "growth" && id == tip.String() && firstBlockReads.Add(1) > 1 {
					return nil, fmt.Errorf("rescanned unchanged prefix")
				}
				if fault == "block id" {
					return blocks[genesis.BlockHash().String()], nil
				}
				return blocks[id], nil
			}
			if fault == "tx id" {
				return txs[parent.TxHash().String()], nil
			}
			return txs[id], nil
		case "getrawmempool":
			mempoolReads.Add(1)
			return []string{child.TxHash().String(), parent.TxHash().String()}, nil
		default:
			return nil, fmt.Errorf("unexpected RPC %s", r.Method)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		var r btcjson.Request
		if err := json.NewDecoder(req.Body).Decode(&r); err != nil {
			t.Error(err)
			return
		}
		result, err := handler(&r)
		var rpcErr *btcjson.RPCError
		if err != nil {
			rpcErr = btcjson.NewRPCError(-1, err.Error())
		}
		_ = json.NewEncoder(writer).Encode(map[string]interface{}{
			"id": r.ID, "result": result, "error": rpcErr,
		})
	}))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://"), &mempoolReads
}

func TestWalletSyncSnapshot(t *testing.T) {
	for _, fault := range []string{"stable", "once", "growth", "empty extension", "moving", "network", "parent",
		"block id", "tx id", "negative", "getcurrentnet", "getbestblock", "recheck", "getblockhash", "getblock",
		"getrawmempool", "getrawtransaction"} {
		t.Run(fault, func(t *testing.T) {
			w := newTestWalletWithNet(t, &chaincfg.ObtcRegTestParams)
			addConfirmedUTXO(t, w, 0, 1000, 1)
			w.applyBroadcast(walletPayment(t, w, wire.OutPoint{Hash: chainhash.Hash{2}}, 500))
			old := *w
			old.confirmed = maps.Clone(w.confirmed)
			old.pending = maps.Clone(w.pending)
			old.pendingSpends = maps.Clone(w.pendingSpends)

			host, reads := snapshotServer(t, w, fault)
			sim, err := newSimulator(cliConfig{
				rpcServer: host, network: "obtcregtest", rpcUser: "test", rpcPass: "test",
				stateFile: filepath.Join(t.TempDir(), "state.json"),
			})
			require.NoError(t, err)
			defer sim.close()
			err = sim.syncWallet(w)
			if fault != "stable" && fault != "once" && fault != "growth" {
				require.Error(t, err)
				if fault == "empty extension" {
					require.ErrorContains(t, err, "block without transactions")
				}
				require.Equal(t, old.currentHeight, w.currentHeight)
				require.Equal(t, old.confirmed, w.confirmed)
				require.Equal(t, old.pending, w.pending)
				require.Equal(t, old.pendingSpends, w.pendingSpends)
				return
			}
			require.NoError(t, err)
			require.Same(t, old.rng, w.rng)
			require.Same(t, old.km, w.km)
			if fault == "growth" {
				require.EqualValues(t, 2, w.currentHeight)
			} else {
				require.EqualValues(t, 1, w.currentHeight)
			}
			require.Empty(t, w.confirmed)
			require.Len(t, w.pending, 1)
			for _, output := range w.pending {
				require.EqualValues(t, 100000, output.Value)
			}
			if fault == "once" {
				require.EqualValues(t, 2, reads.Load())
			}
		})
	}
}

func TestStatusReadOnly(t *testing.T) {
	for _, fault := range []string{"stable", "getblock"} {
		t.Run(fault, func(t *testing.T) {
			w := newTestWalletWithNet(t, &chaincfg.ObtcRegTestParams)
			host, reads := snapshotServer(t, w, fault)
			state := filepath.Join(t.TempDir(), "state.json")
			check := func() {
				t.Helper()
				before := reads.Load()
				err := runStatus([]string{"--statefile=" + state, "--network=obtcregtest", "--rpcserver=" + host})
				if fault == "stable" {
					require.NoError(t, err)
					require.Equal(t, before+1, reads.Load())
				} else {
					require.Error(t, err)
				}
			}
			check()
			_, err := os.Stat(state)
			require.ErrorIs(t, err, os.ErrNotExist)

			// A status query must preserve even the original formatting.
			original := []byte("{\"next_index\": 3}\n")
			require.NoError(t, os.WriteFile(state, original, 0o600))
			check()
			got, err := os.ReadFile(state)
			require.NoError(t, err)
			require.Equal(t, original, got)
		})
	}
}
