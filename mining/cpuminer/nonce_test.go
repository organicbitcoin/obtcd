package cpuminer

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
)

func TestSolveBlockNonceBoundary(t *testing.T) {
	h := setupMinerHarness(t, 1)
	defer h.cleanup()
	tmpl, err := h.generator.NewBlockTemplate(h.minerAddr)
	if err != nil {
		t.Fatal(err)
	}
	block := tmpl.Block
	target := blockchain.CompactToBig(block.Header.Bits)
	// Find two consecutive coinbases for which the last nonce fails and
	// the next nonce zero succeeds. This exercises the real boundary with
	// just two attempts, regardless of the template timestamp.
	solved := func(extra uint64, nonce uint32) bool {
		if err := h.generator.UpdateExtraNonce(block, tmpl.Height, extra); err != nil {
			t.Fatal(err)
		}
		block.Header.Nonce = nonce
		hash := block.BlockHash()
		return blockchain.HashToBig(&hash).Cmp(target) <= 0
	}
	var start uint64
	for ; start < 1024; start++ {
		if !solved(start, maxNonce) && solved(start+1, 0) {
			break
		}
	}
	if start == 1024 {
		t.Fatal("no boundary pair found")
	}
	expected := block.BlockHash()

	m := newTestMiner(h)
	m.updateHashes = make(chan uint64, 1)
	quit := make(chan struct{})
	timeout := time.AfterFunc(2*time.Second, func() { close(quit) })
	defer timeout.Stop()
	if !m.solveBlockFrom(block, tmpl.Height, &time.Ticker{}, quit, start, maxNonce) {
		t.Fatal("failed to advance to the next coinbase")
	}
	if got := block.BlockHash(); got != expected {
		t.Fatalf("block hash %v, want %v on next coinbase", got, expected)
	}
	if n := <-m.updateHashes; n != 4 {
		t.Fatalf("got %d SHA256 hashes, want 4 for two attempts", n)
	}
}

func TestSolveBlockRefreshesTarget(t *testing.T) {
	h := setupMinerHarness(t, 1)
	defer h.cleanup()
	h.params.ReduceMinDifficulty = true
	tmpl, err := h.generator.NewBlockTemplate(h.minerAddr)
	if err != nil {
		t.Fatal(err)
	}

	// Force a timing update before the first hash. The initial compact
	// value decodes to zero and the refresh restores the regtest target.
	tmpl.Block.Header.Bits = 1
	tick := make(chan time.Time, 1)
	tick <- time.Now()
	ticker := &time.Ticker{C: tick}
	m := newTestMiner(h)
	startSpeedMonitor(t, m)
	quit := make(chan struct{})
	timeout := time.AfterFunc(2*time.Second, func() { close(quit) })
	defer timeout.Stop()
	if !m.solveBlock(tmpl.Block, tmpl.Height, ticker, quit) {
		t.Fatalf("no solution after target changed from 1 to %08x", tmpl.Block.Header.Bits)
	}
	hash := tmpl.Block.BlockHash()
	if tmpl.Block.Header.Bits == 1 || blockchain.HashToBig(&hash).Cmp(blockchain.CompactToBig(tmpl.Block.Header.Bits)) > 0 {
		t.Fatalf("invalid solution %s for %08x", hash, tmpl.Block.Header.Bits)
	}
}
