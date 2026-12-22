// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// simulationRPC scripts only the node calls made by an operation. It
// checks the complete request sequence after all client workers stop.
type simulationRPC struct {
	method string
	params string
	result string
}

func simulatorEndpoint(t *testing.T, steps ...simulationRPC) string {
	t.Helper()
	var mu sync.Mutex
	var calls []btcjson.Request
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		require.Len(t, calls, len(steps))
		for i, step := range steps {
			require.Equal(t, step.method, calls[i].Method)
			params, err := json.Marshal(calls[i].Params)
			require.NoError(t, err)
			require.JSONEq(t, step.params, string(params), step.method)
		}
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req btcjson.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		i := len(calls)
		calls = append(calls, req)
		mu.Unlock()
		var err error
		if i >= len(steps) || req.Method != steps[i].method || steps[i].result == "" {
			_, err = fmt.Fprintf(w, `{"id":%v,"error":{"code":-1,"message":"operation failed"}}`, req.ID)
		} else {
			_, err = fmt.Fprintf(w, `{"id":%v,"result":%s}`, req.ID, steps[i].result)
		}
		if err != nil {
			t.Errorf("write %s response: %v", req.Method, err)
		}
	}))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

func scriptedSimulator(t *testing.T, steps ...simulationRPC) *simulator {
	t.Helper()
	host := simulatorEndpoint(t, steps...)
	s, err := newSimulator(cliConfig{
		rpcServer: host, rpcUser: "test", rpcPass: "test", network: "obtcregtest",
		stateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	require.NoError(t, err)
	t.Cleanup(s.close)
	return s
}

func TestMempoolCountUsesAggregate(t *testing.T) {
	s := scriptedSimulator(t,
		simulationRPC{"getmempoolinfo", `[]`, `{"size":3,"bytes":700}`},
		simulationRPC{"getmempoolinfo", `[]`, `{"size":0,"bytes":0}`},
		simulationRPC{"getmempoolinfo", `[]`, `{"bytes":700}`},
		simulationRPC{"getmempoolinfo", `[]`, ""},
	)
	got, err := s.mempoolCount()
	require.NoError(t, err)
	require.EqualValues(t, 3, got)
	got, err = s.mempoolCount()
	require.NoError(t, err)
	require.Zero(t, got)
	_, err = s.mempoolCount()
	require.ErrorContains(t, err, "size")
	_, err = s.mempoolCount()
	require.ErrorContains(t, err, "operation failed")
}

func TestMineBlocksSequence(t *testing.T) {
	id := strings.Repeat("12", 32)
	done := simulationRPC{"generate", `[1]`, `["` + id + `"]`}
	busy := simulationRPC{"getgenerate", `[]`, `true`}
	idle := simulationRPC{"getgenerate", `[]`, `false`}
	stop := simulationRPC{"setgenerate", `[false,-1]`, `null`}
	for _, tc := range []struct {
		name    string
		steps   []simulationRPC
		failure string
	}{
		{"idle", []simulationRPC{idle, done}, ""},
		{"stop", []simulationRPC{busy, stop, done}, ""},
		{"status failed", []simulationRPC{{"getgenerate", `[]`, ""}}, "check continuous miner"},
		{"stop failed", []simulationRPC{busy, {"setgenerate", `[false,-1]`, ""}}, "stop continuous miner"},
		{"generate failed", []simulationRPC{idle, {"generate", `[1]`, ""}}, "operation failed"},
		{"short reply", []simulationRPC{idle, {"generate", `[1]`, `[]`}}, "expected 1"},
		{"extra reply", []simulationRPC{idle, {"generate", `[1]`, `["` + id + `","` + id + `"]`}}, "expected 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := scriptedSimulator(t, tc.steps...)
			s.wallet.pendingSpends[wire.OutPoint{}] = struct{}{}
			blocks, err := s.mineBlocks(0)
			require.NoError(t, err)
			require.Empty(t, blocks)
			require.Len(t, s.wallet.pendingSpends, 1)
			blocks, err = s.mineBlocks(1)
			if tc.failure != "" {
				require.ErrorContains(t, err, tc.failure)
				require.Nil(t, blocks)
				require.Len(t, s.wallet.pendingSpends, 1)
				return
			}
			require.NoError(t, err)
			require.Len(t, blocks, 1)
			require.Equal(t, id, blocks[0].String())
			require.Empty(t, s.wallet.pendingSpends)
		})
	}
}

func emptySnapshot() []simulationRPC {
	net := &chaincfg.ObtcRegTestParams
	tip := simulationRPC{"getbestblock", `[]`, fmt.Sprintf(`{"hash":%q,"height":0}`, net.GenesisHash.String())}
	return []simulationRPC{
		{"getcurrentnet", `[]`, fmt.Sprintf("%d", net.Net)},
		tip,
		{"getrawmempool", `[false]`, `[]`},
		tip,
	}
}

func TestFundingStaleHeight(t *testing.T) {
	blocks := int(chaincfg.ObtcRegTestParams.CoinbaseMaturity) + 1
	ids := make([]string, blocks)
	for i := range ids {
		ids[i] = fmt.Sprintf(`"%064x"`, i+1)
	}
	steps := append(emptySnapshot(),
		simulationRPC{"getgenerate", `[]`, `false`},
		simulationRPC{"generate", fmt.Sprintf("[%d]", blocks), "[" + strings.Join(ids, ",") + "]"})
	steps = append(steps, emptySnapshot()...)
	s := scriptedSimulator(t, steps...)
	require.ErrorContains(t, s.prepareUTXOs(1, 10000, 1, 1), "did not advance")
	require.Zero(t, s.wallet.currentHeight)
	require.EqualValues(t, 1, s.wallet.km.nextIndex)
}

// Only these in-memory HTTP fixtures see the unsigned payment.
func TestMirrorFailureKeepsPrimaryState(t *testing.T) {
	w := newTestWalletWithNet(t, &chaincfg.ObtcRegTestParams)
	prev := wire.OutPoint{Hash: chainhash.Hash{7}}
	tx := walletPayment(t, w, prev, 90000)
	var raw bytes.Buffer
	require.NoError(t, tx.Serialize(&raw))
	params := fmt.Sprintf(`["%x",0]`, raw.Bytes())
	id := tx.TxHash().String()
	info := simulationRPC{"getinfo", `[]`, `{"version":250000}`}
	success := simulationRPC{"sendrawtransaction", params, fmt.Sprintf("%q", id)}
	failure := simulationRPC{"sendrawtransaction", params, ""}

	for _, tc := range []struct {
		name      string
		primary   simulationRPC
		mirror    []simulationRPC
		wantError string
	}{
		{"primary failed", failure, nil, "operation failed"},
		{"mirror failed", success, []simulationRPC{info, failure}, "mirror broadcast"},
		{"both accepted", success, []simulationRPC{info, success}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := newSimulator(cliConfig{
				rpcServer: simulatorEndpoint(t, info, tc.primary), rpcUser: "test", rpcPass: "test",
				mirrorRPCServer: simulatorEndpoint(t, tc.mirror...), mirrorRPCUser: "test", mirrorRPCPass: "test",
				network: "obtcregtest", stateFile: filepath.Join(t.TempDir(), "state.json"),
			})
			require.NoError(t, err)
			defer s.close()
			addConfirmedUTXO(t, s.wallet, 0, 100000, 7)
			got, err := s.sendRawTx(tx)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
			if tc.primary == failure {
				require.Empty(t, got)
				require.Contains(t, s.wallet.confirmed, prev)
				require.Empty(t, s.wallet.pending)
				return
			}
			require.Equal(t, id, got)
			require.Empty(t, s.wallet.confirmed)
			require.Contains(t, s.wallet.pendingSpends, prev)
			require.Contains(t, s.wallet.pending, wire.OutPoint{Hash: tx.TxHash()})
		})
	}
	require.False(t, isIgnorableMirrorErr(nil))
	require.False(t, isIgnorableMirrorErr(errors.New("rejected")))
	for _, msg := range []string{"Already have transaction", "already exists", "already in the mempool"} {
		require.True(t, isIgnorableMirrorErr(errors.New(msg)))
	}
}

func TestPrepareStateLifecycle(t *testing.T) {
	dir := t.TempDir()
	primary := filepath.Join(dir, "main.json")
	recipient := filepath.Join(dir, "peer.json")
	host := simulatorEndpoint(t,
		simulationRPC{"getcurrentnet", `[]`, ""},
		simulationRPC{"getmempoolinfo", `[]`, `{"size":0,"bytes":0}`},
		simulationRPC{"getmempoolinfo", `[]`, ""},
	)
	args := []string{"prepare", "--statefile=" + primary, "--network=obtcregtest",
		"--recipient-statefile=" + recipient, "--recipient-seed-tag=recipient", "--rpcserver=" + host}
	require.ErrorContains(t, run(append(args, "--mirror-rpcserver=bad:port")), "mirror rpc")
	require.ErrorContains(t, run(append(args, "--utxos=1")), "operation failed")
	require.NoFileExists(t, primary)
	require.NoFileExists(t, recipient)
	require.NoError(t, os.WriteFile(recipient, []byte(`{}`), 0o600))
	require.ErrorContains(t, run(args), "next_index")
	require.NoFileExists(t, primary)
	require.NoError(t, os.WriteFile(recipient, []byte(`{"next_index":4}`), 0o600))
	// A zero target requires no block generation or payments.
	require.NoError(t, run(append(args, "--utxos=0")))
	first, err := readState(primary)
	require.NoError(t, err)
	second, err := readState(recipient)
	require.NoError(t, err)
	require.EqualValues(t, 1, first.NextIndex)
	require.EqualValues(t, 4, second.NextIndex)
	require.NotEmpty(t, first.MiningAddress)
	require.NotEqual(t, first.MiningAddress, second.MiningAddress)
	require.Equal(t, chaincfg.ObtcRegTestParams.Name, second.Network)
	require.ErrorContains(t, run(append(args, "--utxos=0")), "get mempool info")
	for _, path := range []string{primary, recipient} {
		release, err := lockStateFile(path, 0)
		require.NoError(t, err)
		release()
	}
}

func TestCommandOutputFailures(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	args := []string{"--statefile=" + path, "--network=obtcregtest"}
	w := newTestWalletWithNet(t, &chaincfg.ObtcRegTestParams)
	statusHost, _ := snapshotServer(t, w, "stable")
	prepareHost := simulatorEndpoint(t,
		simulationRPC{"getmempoolinfo", `[]`, `{"size":0,"bytes":0}`})

	// Use a closed file so the failure is deterministic even on systems
	// that deliver SIGPIPE for a closed standard output pipe.
	f, err := os.CreateTemp(dir, "closed")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	previous := os.Stdout
	defer func() { os.Stdout = previous }()
	os.Stdout = f
	miningErr := runMiningAddr(args)
	statusErr := runStatus(append(args, "--rpcserver="+statusHost))
	require.NoFileExists(t, path)
	newErr := runNewAddr(args)
	prepareErr := runPrepare(append(args, "--rpcserver="+prepareHost, "--utxos=0"))

	// Losing the output cannot roll back a published address or leave
	// the next command waiting on a lock.
	saved, err := readState(path)
	require.NoError(t, err)
	require.EqualValues(t, 2, saved.NextIndex)
	release, err := lockStateFile(path, 0)
	require.NoError(t, err)
	release()
	for name, err := range map[string]error{
		"miningaddr": miningErr, "status": statusErr,
		"newaddr": newErr, "prepare": prepareErr,
	} {
		if !errors.Is(err, os.ErrClosed) {
			t.Errorf("%s lost the output failure: got %v", name, err)
		}
	}
}

func TestCommandSummaries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "primary.json")
	recipient := filepath.Join(dir, "other wallet.json")
	args := []string{"--statefile=" + path, "--network=obtcregtest"}
	w := newTestWalletWithNet(t, &chaincfg.ObtcRegTestParams)
	address, err := w.km.miningAddress()
	require.NoError(t, err)
	statusHost, _ := snapshotServer(t, w, "stable")
	prepareHost := simulatorEndpoint(t,
		simulationRPC{"getmempoolinfo", `[]`, `{"size":3,"bytes":700}`})

	out, err := os.CreateTemp(dir, "summaries")
	require.NoError(t, err)
	previous := os.Stdout
	defer func() { os.Stdout = previous }()
	os.Stdout = out
	statusErr := runStatus(append(args, "--rpcserver="+statusHost))
	prepareErr := runPrepare(append(args, "--rpcserver="+prepareHost, "--utxos=0",
		"--recipient-statefile="+recipient, "--recipient-seed-tag=recipient"))
	require.NoError(t, out.Close())
	require.NoError(t, statusErr)
	require.NoError(t, prepareErr)
	got, err := os.ReadFile(out.Name())
	require.NoError(t, err)
	// Keep the line-oriented output used by scripts, including paths
	// with spaces. Status uses its snapshot, prepare the post-save count.
	want := "network=obtcregtest\nheight=1\nmining_address=" + address.EncodeAddress() +
		"\nnext_index=1\nconfirmed_utxos=0\nspendable_utxos=0\nspendable_balance_sat=0\nmempool_txs=2\n" +
		"prepared_utxos=0\nprepared_balance_sat=0\nmempool_txs=3\nrecipient_statefile=" + recipient + "\n"
	require.Equal(t, want, string(got))
}
