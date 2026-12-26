// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"encoding/hex"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

type emptyRPCTxSource struct{}

func (emptyRPCTxSource) LastUpdated() time.Time               { return time.Time{} }
func (emptyRPCTxSource) MiningDescs() []*mining.TxDesc        { return nil }
func (emptyRPCTxSource) HaveTransaction(*chainhash.Hash) bool { return false }

// newPreviewRPC builds an isolated regtest chain. A split height-one coinbase
// gives the expiry index a deterministic same-height group. Its last outpoint
// has the lowest amount, so it must come first in the REAP prefix.
func newPreviewRPC(t testing.TB, height int32, outputs int) *rpcServer {
	t.Helper()
	params := chaincfg.ObtcRegTestParams
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "rpc.db"), params.Net)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return newPreviewOnDB(t, db, height, outputs)
}

func newPreviewOnDB(t testing.TB, db database.DB, height int32, outputs int,
	extra ...indexers.Indexer) *rpcServer {
	t.Helper()
	params := chaincfg.ObtcRegTestParams
	idx, err := expiryindex.NewExpiryIndex(db, &params)
	if err != nil {
		t.Fatal(err)
	}
	clock := blockchain.NewMedianTime()
	sig := txscript.NewSigCache(1000)
	hashes := txscript.NewHashCache(1000)
	chain, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: &params, TimeSource: clock,
		UtxoCacheMaxSize: 8 << 20, SigCache: sig, HashCache: hashes,
		ReapPrefixSource: idx, IndexManager: indexers.NewManager(db, append([]indexers.Indexer{idx}, extra...)),
		IndexManagerSetup: func(c *blockchain.BlockChain) error {
			idx.SetChainAccessor(blockchain.NewExpiryChainAccessor(c))
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	generator := mining.NewBlkTmplGenerator(&mining.Policy{BlockMaxWeight: defaultBlockMaxWeight},
		&params, emptyRPCTxSource{}, chain, clock, sig, hashes)
	generator.SetExpiryCommitmentSource(idx)
	generator.SetREAPIndex(idx)
	for h := int32(1); h <= height; h++ {
		template, err := generator.NewBlockTemplate(nil)
		if err != nil {
			t.Fatalf("template %d: %v", h, err)
		}
		msg := template.Block
		if h == 1 && outputs > 0 {
			cb := msg.Transactions[0]
			cb.TxOut = make([]*wire.TxOut, outputs)
			for i := range cb.TxOut {
				cb.TxOut[i] = wire.NewTxOut(1000, []byte{txscript.OP_TRUE})
			}
			cb.TxOut[outputs-1].Value = 1
			msg.Header.MerkleRoot = cb.TxHash()
		}
		block := btcutil.NewBlock(msg)
		block.SetHeight(h)
		main, orphan, err := chain.ProcessBlock(block, blockchain.BFNoPoWCheck)
		if err != nil || !main || orphan {
			t.Fatalf("block %d: main=%t orphan=%t err=%v", h, main, orphan, err)
		}
	}
	return &rpcServer{cfg: rpcserverConfig{
		DB: db, Chain: chain, ChainParams: &params, ExpiryIndex: idx, Generator: generator, TimeSource: clock,
	}}
}

func TestREAPPreviewMatchesTemplate(t *testing.T) {
	// The old RPC sampled only the first 20*600 rows in outpoint order.
	const count = 12_001
	s := newPreviewRPC(t, 144, count)
	response, err := handleGetReapPlan(s, btcjson.NewGetReapPlanCmd(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := response.(*btcjson.GetReapPlanResult)
	template, err := s.cfg.Generator.NewBlockTemplate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(template.Block.Transactions) != 2 {
		t.Fatal("missing template REAP")
	}
	tx := template.Block.Transactions[1]
	inputs := make([]wire.OutPoint, len(tx.TxIn))
	for i, in := range tx.TxIn {
		inputs[i] = in.PreviousOutPoint
	}
	if len(inputs) != 201 || inputs[0].Index != count-1 ||
		got.Picked != len(inputs) || got.MarkerHash != reap.MarkerDigest(inputs) ||
		got.Height != template.Height || got.ParentHash != template.Block.Header.PrevBlock.String() ||
		!got.Enabled || !got.Active ||
		got.TaxTotal != template.Fees[1] || got.TaxTotal != 60_001 ||
		got.RefundTotal != 140_000 || got.EstWeight <= 0 {
		t.Fatalf("preview %+v differs from strict template with %d inputs", got, len(inputs))
	}
	// The generator reserves a maximum-sized block transaction count.
	// An exclusive limit exactly at the untrimmed plan must trim one.
	limit := uint32(blockchain.GetBlockWeight(btcutil.NewBlock(template.Block)) +
		(wire.MaxVarIntPayload-1)*blockchain.WitnessScaleFactor)
	generator := mining.NewBlkTmplGenerator(&mining.Policy{BlockMaxWeight: limit},
		s.cfg.ChainParams, emptyRPCTxSource{}, s.cfg.Chain, s.cfg.TimeSource,
		txscript.NewSigCache(1000), txscript.NewHashCache(1000))
	generator.SetExpiryCommitmentSource(s.cfg.ExpiryIndex)
	generator.SetREAPIndex(s.cfg.ExpiryIndex)
	s.cfg.Generator = generator
	preview, err := handleGetReapPlan(s, btcjson.NewGetReapPlanCmd(), nil)
	if err != nil {
		t.Fatal(err)
	}
	trimmed := preview.(*btcjson.GetReapPlanResult)
	tmpl, err := generator.NewBlockTemplate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tmpl.Block.Transactions) != 2 || len(tmpl.Block.Transactions[1].TxIn) != trimmed.Picked ||
		tmpl.Fees[1] != trimmed.TaxTotal {
		t.Fatalf("trimmed template differs from preview: %+v", trimmed)
	}
	if trimmed.Picked != len(inputs)-1 || trimmed.MarkerHash != reap.MarkerDigest(inputs[:len(inputs)-1]) ||
		trimmed.TaxTotal != 59_701 || trimmed.RefundTotal != 139_300 {
		t.Fatalf("wrong budgeted prefix: %+v", trimmed)
	}
}

func TestListExpiringAmountPages(t *testing.T) {
	s := newPreviewRPC(t, 1, 1001)
	h := int32(145)
	maxRows := 2000
	list := func(cmd *btcjson.ListExpiringCmd) *btcjson.ListExpiringResult {
		t.Helper()
		result, err := handleListExpiring(s, cmd, nil)
		if err != nil {
			t.Fatal(err)
		}
		return result.(*btcjson.ListExpiringResult)
	}
	first := list(btcjson.NewListExpiringCmd(&h, &h, &maxRows, nil))
	if first.TotalResults != 1000 || first.NextHeight == nil || *first.NextHeight != h || first.NextOutpoint == nil {
		t.Fatalf("missing capped page/cursor: results=%d", first.TotalResults)
	}
	for i, r := range first.ExpiringUTXOs {
		if int(r.Vout) != i || r.AmountSat != 1000 || r.CreateHeight != 1 || r.BlocksToExpiry != 144 {
			t.Fatalf("row %d: %+v", i, r)
		}
	}
	excludeAll := int64(1001)
	filtered := list(btcjson.NewListExpiringCmd(&h, &h, &maxRows, nil, &excludeAll))
	if filtered.TotalResults != 0 || filtered.NextHeight == nil || *filtered.NextHeight != h ||
		filtered.NextOutpoint == nil || *filtered.NextOutpoint != *first.NextOutpoint {
		t.Fatalf("filtered page did not advance: %+v", filtered)
	}
	last := list(btcjson.NewListExpiringCmd(filtered.NextHeight, &h, &maxRows, filtered.NextOutpoint))
	if last.TotalResults != 1 || last.ExpiringUTXOs[0].Vout != 1000 || last.ExpiringUTXOs[0].AmountSat != 1 ||
		last.NextHeight != nil || last.NextOutpoint != nil {
		t.Fatalf("wrong final page: %+v", last)
	}
}

func TestGBTExpiryCommitmentModes(t *testing.T) {
	s := newPreviewRPC(t, 109, 0)
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), s.cfg.ChainParams)
	if err != nil {
		t.Fatal(err)
	}
	template, err := s.cfg.Generator.NewBlockTemplate(addr)
	if err != nil {
		t.Fatal(err)
	}
	state := newGbtWorkState(s.cfg.TimeSource)
	state.template = template
	state.prevHash = &template.Block.Header.PrevBlock
	state.lastGenerated = time.Now()
	state.Lock()
	defer state.Unlock()
	value, err := state.blockTemplateResult(true, nil)
	if err != nil {
		t.Fatal(err)
	}
	full, err := state.blockTemplateResult(false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if value.CoinbaseValue == nil || value.CoinbaseTxn != nil || value.CoinbaseAux == nil ||
		full.CoinbaseTxn == nil || full.CoinbaseValue != nil || full.CoinbaseAux != nil {
		t.Fatal("coinbase value and transaction modes must stay distinct")
	}
	raw, err := hex.DecodeString(full.CoinbaseTxn.Data)
	if err != nil {
		t.Fatal(err)
	}
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	coinbase := btcutil.NewTx(&tx)
	version, root, found := expiryindex.ExtractExpiryCommitment(coinbase)
	if !found || version != expiryindex.ExpiryCommitmentVersion || expiryindex.CountExpiryCommitments(coinbase) != 1 ||
		tx.TxOut[0].Value != *value.CoinbaseValue {
		t.Fatal("full coinbase must preserve the payout and a single expiry commitment")
	}
	// Value-mode callers can match their parent with getexpirycommitment.
	result, err := handleGetExpiryCommitment(s, btcjson.NewGetExpiryCommitmentCmd(), nil)
	if err != nil {
		t.Fatal(err)
	}
	commitment := result.(*btcjson.GetExpiryCommitmentResult)
	if commitment.Active || !commitment.ActiveAtNextHeight ||
		commitment.TipHash != value.PreviousHash || int64(commitment.TipHeight)+1 != value.Height ||
		commitment.Root != hex.EncodeToString(root[:]) {
		t.Fatalf("commitment differs from template parent: %+v", commitment)
	}
}

func BenchmarkOBTCPreviewRPC(b *testing.B) {
	s := newPreviewRPC(b, 144, 12_001)
	h := int32(145)
	b.Run("getreapplan", func(b *testing.B) {
		cmd := btcjson.NewGetReapPlanCmd()
		b.ReportAllocs()
		for b.Loop() {
			if _, err := handleGetReapPlan(s, cmd, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("listexpiring", func(b *testing.B) {
		cmd := btcjson.NewListExpiringCmd(&h, &h, nil, nil)
		b.ReportAllocs()
		for b.Loop() {
			if _, err := handleListExpiring(s, cmd, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
}
