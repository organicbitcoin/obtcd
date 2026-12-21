// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestGeneratedBlockIDs(t *testing.T) {
	addr := rpcAddress(t)
	want := []*chainhash.Hash{{0x2a}, {0x01}}
	hashes := fmt.Sprintf(`[%q,%q]`, want[0].String(), want[1].String())
	client := scriptedRPC(t,
		rpcStep{"generate", `[2]`, hashes},
		rpcStep{"generatetoaddress", fmt.Sprintf(`[2,%q]`, addr.EncodeAddress()), hashes},
		rpcStep{"generatetoaddress", fmt.Sprintf(`[2,%q,0]`, addr.EncodeAddress()), `[]`},
	)
	got, err := client.Generate(2)
	require.NoError(t, err)
	require.Equal(t, want, got)
	got, err = client.GenerateToAddress(2, addr, nil)
	require.NoError(t, err)
	require.Equal(t, want, got)
	// Exhausting the attempt limit can produce fewer blocks than requested.
	attempts := int64(0)
	got, err = client.GenerateToAddress(2, addr, &attempts)
	require.NoError(t, err)
	require.Equal(t, []*chainhash.Hash{}, got)
	for _, invalid := range []btcutil.Address{nil, (*btcutil.AddressScriptHash)(nil)} {
		_, err := client.GenerateToAddress(1, invalid, nil)
		require.ErrorIs(t, err, ErrInvalidParam)
	}
}

func TestIncompleteGeneratedBlockIDs(t *testing.T) {
	id := replyJSON(t, chainhash.Hash{0x2a}.String())
	for _, raw := range []string{`null`, `[null]`, `["ab"]`, `[` + id + `,""]`, `[` + id + `,null]`} {
		got, err := FutureGenerateResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, got)
		got, err = FutureGenerateToAddressResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, got)
	}
}

func submissionFixture(t *testing.T) (*btcutil.Block, string) {
	t.Helper()
	msg := &wire.MsgBlock{Transactions: []*wire.MsgTx{rpcTransaction(true)}}
	var encoded bytes.Buffer
	require.NoError(t, msg.Serialize(&encoded))
	return btcutil.NewBlock(msg), hex.EncodeToString(encoded.Bytes())
}

// Concurrent readers of the same block must not race to populate
// btcutil.Block's cached serialization. The mock sees identical bytes.
func TestSubmitBlockSharedInput(t *testing.T) {
	block, expected := submissionFixture(t)
	const workers = 16
	steps := make([]rpcStep, workers)
	for i := range steps {
		steps[i] = rpcStep{"submitblock", fmt.Sprintf(`[%q]`, expected), `null`}
	}
	client := scriptedRPC(t, steps...)
	start := make(chan struct{})
	done := make(chan error, workers)
	for range workers {
		go func() {
			<-start
			done <- client.SubmitBlock(block, nil)
		}()
	}
	close(start)
	for range workers {
		require.NoError(t, <-done)
	}
}

func TestSubmitBlockReplies(t *testing.T) {
	block, expected := submissionFixture(t)
	client := scriptedRPC(t,
		rpcStep{"submitblock", fmt.Sprintf(`[%q,{"workid":"w1"}]`, expected), `null`},
		rpcStep{"submitblock", fmt.Sprintf(`[%q]`, expected), `"duplicate"`},
	)
	require.NoError(t, client.SubmitBlock(block, &btcjson.SubmitBlockOptions{WorkID: "w1"}))
	require.EqualError(t, client.SubmitBlock(block, nil), "duplicate")
	require.NoError(t, FutureSubmitBlockResult(snapshotResult("  null\n")).Receive())
	require.Error(t, FutureSubmitBlockResult(snapshotResult(`{}`)).Receive())
}

func TestSubmitBlockMissingInputs(t *testing.T) {
	client := scriptedRPC(t)
	for _, block := range []*btcutil.Block{
		nil, btcutil.NewBlock(nil),
		btcutil.NewBlock(&wire.MsgBlock{Transactions: []*wire.MsgTx{nil}}),
		btcutil.NewBlock(&wire.MsgBlock{Transactions: []*wire.MsgTx{{TxIn: []*wire.TxIn{nil}}}}),
		btcutil.NewBlock(&wire.MsgBlock{Transactions: []*wire.MsgTx{{TxOut: []*wire.TxOut{nil}}}}),
	} {
		require.ErrorIs(t, client.SubmitBlock(block, nil), ErrInvalidParam)
	}
}

func TestMiningStatistics(t *testing.T) {
	client := scriptedRPC(t,
		rpcStep{"getgenerate", `[]`, `false`},
		rpcStep{"setgenerate", `[false,0]`, `null`},
		rpcStep{"gethashespersec", `[]`, `0`},
		rpcStep{"getnetworkhashps", `[]`, `12.5`},
		rpcStep{"getnetworkhashps", `[-1]`, `3.75`},
		rpcStep{"getnetworkhashps", `[120,0]`, `0`},
		rpcStep{"getmininginfo", `[]`, `{"blocks":0,"difficulty":1,"networkhashps":0}`},
		rpcStep{"getwork", `[]`, `{"data":"00","target":"11"}`},
		rpcStep{"getwork", `["00"]`, `false`},
	)
	enabled, err := client.GetGenerate()
	require.NoError(t, err)
	require.False(t, enabled)
	require.NoError(t, client.SetGenerate(false, 0))
	rate, err := client.GetHashesPerSec()
	require.NoError(t, err)
	require.Zero(t, rate)
	estimate, err := client.GetNetworkHashPS()
	require.NoError(t, err)
	require.Equal(t, 12.5, estimate)
	estimate, err = client.GetNetworkHashPS2(-1)
	require.NoError(t, err)
	require.Equal(t, 3.75, estimate)
	estimate, err = client.GetNetworkHashPS3(120, 0)
	require.NoError(t, err)
	require.Zero(t, estimate)
	info, err := client.GetMiningInfo()
	require.NoError(t, err)
	require.Zero(t, info.Blocks)
	require.Equal(t, 1.0, info.Difficulty)
	work, err := client.GetWork()
	require.NoError(t, err)
	require.Equal(t, "11", work.Target)
	accepted, err := client.GetWorkSubmit(work.Data)
	require.NoError(t, err)
	require.False(t, accepted)
}

func TestMiningResultErrors(t *testing.T) {
	for _, raw := range []string{`null`, `{}`, `"0"`, `-1`} {
		_, err := FutureGetHashesPerSecResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		_, err = FutureGetNetworkHashPS(snapshotResult(raw)).Receive()
		require.Error(t, err)
		_, err = FutureGetGenerateResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		_, err = FutureGetWorkSubmit(snapshotResult(raw)).Receive()
		require.Error(t, err)
		_, err = FutureGetWork(snapshotResult(raw)).Receive()
		require.Error(t, err)
		_, err = FutureGetMiningInfoResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
	}
	// Preserve the historical -1 indicator for a failed call.
	local, err := FutureGetHashesPerSecResult(newFutureError(ErrClientShutdown)).Receive()
	require.ErrorIs(t, err, ErrClientShutdown)
	require.EqualValues(t, -1, local)
	net, err := FutureGetNetworkHashPS(newFutureError(ErrClientShutdown)).Receive()
	require.ErrorIs(t, err, ErrClientShutdown)
	require.EqualValues(t, -1, net)
}
