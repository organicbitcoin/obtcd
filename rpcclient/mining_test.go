// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"strings"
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

func TestBlockTemplateVariants(t *testing.T) {
	id := replyJSON(t, chainhash.Hash{0x5a}.String())
	common := `{"previousblockhash":` + id + `,"height":3,"transactions":[],"bits":"207fffff",`
	proposal := &btcjson.TemplateRequest{Mode: "proposal", Data: "00"}
	client := scriptedRPC(t,
		rpcStep{"getblocktemplate", `[]`, common + `"coinbasevalue":0}`},
		rpcStep{"getblocktemplate", `[{"capabilities":["coinbasetxn"],"sizelimit":false}]`,
			common + `"coinbasetxn":{"data":"01"},"default_expiry_commitment":"51"}`},
		rpcStep{"getblocktemplate", `[{"mode":"proposal","data":"00"}]`, `null`},
		rpcStep{"getblocktemplate", `[{"mode":"proposal","data":"00"}]`, `"bad-prevblk"`},
	)
	value, err := client.GetBlockTemplate(nil)
	require.NoError(t, err)
	require.NotNil(t, value.CoinbaseValue)
	require.Zero(t, *value.CoinbaseValue)
	require.Nil(t, value.CoinbaseTxn)
	full, err := client.GetBlockTemplate(&btcjson.TemplateRequest{Capabilities: []string{"coinbasetxn"}, SizeLimit: false})
	require.NoError(t, err)
	require.Equal(t, value.PreviousHash, full.PreviousHash)
	require.Nil(t, full.CoinbaseValue)
	require.NotNil(t, full.CoinbaseTxn)
	require.Equal(t, "51", full.DefaultExpiryCommitment)
	_, err = client.GetBlockTemplate(proposal)
	require.NoError(t, err)
	_, err = client.GetBlockTemplate(proposal)
	require.EqualError(t, err, "bad-prevblk")
}

func TestBlockTemplateRejectionObject(t *testing.T) {
	result, err := FutureGetBlockTemplateResponse(snapshotResult(`{"reject-reason":"stale"}`)).Receive()
	require.NoError(t, err)
	require.Equal(t, "stale", result.RejectReason)
}

func TestBlockTemplateTransactionRows(t *testing.T) {
	parent := rpcTransaction(false)
	child := rpcTransaction(true)
	child.TxIn[0].PreviousOutPoint = wire.OutPoint{Hash: parent.TxHash()}
	first := fmt.Sprintf(`{"data":%q}`, encodeTxHex(t, parent))
	second := fmt.Sprintf(`{"data":%q,"txid":%q,"hash":%q,"depends":[1]}`,
		encodeTxHex(t, child), child.TxHash().String(), child.WitnessHash().String())
	decode := func(rows string) (*btcjson.GetBlockTemplateResult, error) {
		raw := fmt.Sprintf(`{"height":1,"previousblockhash":%q,"coinbasevalue":0,"transactions":%s}`,
			chainhash.Hash{}.String(), rows)
		return FutureGetBlockTemplateResponse(snapshotResult(raw)).Receive()
	}
	good, err := decode("[" + first + "," + second + "]")
	require.NoError(t, err)
	require.Len(t, good.Transactions, 2)
	require.Equal(t, []int64{1}, good.Transactions[1].Depends)
	require.NotEqual(t, good.Transactions[1].TxID, good.Transactions[1].Hash)
	for _, rows := range []string{
		`null`, `[null]`, `[{}]`, `[{"data":null}]`,
		`[{"data":"00","hash":"01"}]`, `[{"data":"00","txid":"01"}]`,
		`[{"data":"00","depends":[0]}]`, `[{"data":"00","depends":[-1]}]`,
		"[" + second + "]", // The first row cannot depend on itself.
		"[" + first + `,{"data":"00","depends":[3]}]`,
	} {
		got, err := decode(rows)
		if err == nil || got != nil {
			t.Errorf("accepted inconsistent template rows %s", rows)
		}
	}
}

func TestBlockTemplateInconsistentFields(t *testing.T) {
	base := `{"height":1,"transactions":[],"previousblockhash":` + replyJSON(t, chainhash.Hash{}.String())
	for _, raw := range []string{
		`{}`, `false`, `{"height":1,"previousblockhash":"ff","coinbasevalue":0,"transactions":[]}`,
		base + `}`, base + `,"coinbasevalue":-1}`, base + `,"coinbasetxn":{}}`,
		base + `,"coinbasetxn":{"data":"01"},"coinbasevalue":0}`,
	} {
		got, err := FutureGetBlockTemplateResponse(snapshotResult(raw)).Receive()
		require.Error(t, err, raw)
		require.Nil(t, got)
	}
}

func TestBlockTemplateNullDependsOnSentMode(t *testing.T) {
	client := scriptedRPC(t,
		rpcStep{"getblocktemplate", `[]`, `null`},
		rpcStep{"getblocktemplate", `[{"mode":"template"}]`, `null`},
		rpcStep{"getblocktemplate", `[{"mode":"proposal","data":"00"}]`, `null`},
	)
	implicit := client.GetBlockTemplateAsync(nil)
	params := &btcjson.TemplateRequest{Mode: "template"}
	explicit := client.GetBlockTemplateAsync(params)
	params.Mode, params.Data = "proposal", "00"
	proposal := client.GetBlockTemplateAsync(params)
	params.Mode = "template"

	accepted, err := proposal.Receive()
	require.NoError(t, err)
	require.NotNil(t, accepted)
	for _, f := range []FutureGetBlockTemplateResponse{implicit, explicit} {
		result, err := f.Receive()
		require.Error(t, err)
		require.Nil(t, result)
	}
}

func TestGeneratedBlockCount(t *testing.T) {
	addr := rpcAddress(t)
	id := chainhash.Hash{0xab}.String()
	one := replyJSON(t, []string{id})
	duplicate := replyJSON(t, []string{id, strings.ToUpper(id)})
	two := replyJSON(t, []string{id, chainhash.Hash{1}.String()})
	c := scriptedRPC(t,
		rpcStep{"generate", "[2]", one},
		rpcStep{"generate", "[1]", two},
		rpcStep{"generate", "[2]", duplicate},
		rpcStep{"generatetoaddress", fmt.Sprintf("[2,%q]", addr.EncodeAddress()), one},
		rpcStep{"generatetoaddress", fmt.Sprintf("[1,%q]", addr.EncodeAddress()), two},
		rpcStep{"generatetoaddress", fmt.Sprintf("[2,%q]", addr.EncodeAddress()), duplicate},
	)
	for _, n := range []uint32{2, 1, 2} {
		blocks, err := c.Generate(n)
		require.Error(t, err)
		require.Nil(t, blocks)
	}
	partial, err := c.GenerateToAddress(2, addr, nil)
	require.NoError(t, err)
	require.Len(t, partial, 1)
	extra, err := c.GenerateToAddress(1, addr, nil)
	require.Error(t, err)
	require.Nil(t, extra)
	repeated, err := c.GenerateToAddress(2, addr, nil)
	require.ErrorContains(t, err, "duplicate")
	require.Nil(t, repeated)
}
