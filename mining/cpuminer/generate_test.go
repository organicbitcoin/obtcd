package cpuminer

import (
	"context"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
)

func TestGenerateNBlocksSubmissionFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		orphan  bool
		failure error
	}{
		{"orphan", true, nil},
		{"rule", false, blockchain.RuleError{ErrorCode: blockchain.ErrHighHash, Description: "rejected block"}},
		{"processing", false, errors.New("processing failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setupMinerHarness(t, 1)
			defer h.cleanup()
			m := newTestMiner(h)
			calls := 0
			m.cfg.ProcessBlock = func(b *btcutil.Block, flags blockchain.BehaviorFlags) (bool, error) {
				calls++
				if calls == 2 {
					return tc.orphan, tc.failure
				}
				_, orphan, err := h.chain.ProcessBlock(b, flags)
				return orphan, err
			}
			hashes, err := m.GenerateNBlocks(3)
			if err == nil || (tc.failure != nil && !errors.Is(err, tc.failure)) {
				t.Errorf("error = %v, want submission failure", err)
			}
			if calls != 2 || len(hashes) != 1 || *hashes[0] != h.chain.BestSnapshot().Hash {
				t.Errorf("%d submissions, %d results, want only the first accepted block", calls, len(hashes))
			}
			if m.IsMining() || m.discreteMining {
				t.Fatal("generator still active after failure")
			}
			if hashes, err := m.GenerateNBlocks(1); err != nil || len(hashes) != 1 {
				t.Fatalf("restart after failure returned %d hashes, err %v", len(hashes), err)
			}
		})
	}
}

type failOnceSnapshot struct {
	index   *expiryindex.ExpiryIndex
	failure error
}

func (s *failOnceSnapshot) GetAccumulatorSnapshot() (expiryindex.AccumulatorSnapshot, error) {
	if err := s.failure; err != nil {
		s.failure = nil
		return expiryindex.AccumulatorSnapshot{}, err
	}
	return s.index.GetAccumulatorSnapshot()
}

func TestGenerateNBlocksTemplateFailure(t *testing.T) {
	h := setupMinerHarness(t, 109)
	defer h.cleanup()
	failure := errors.New("snapshot unavailable")
	h.generator.SetExpiryCommitmentSource(&failOnceSnapshot{h.reapIndex, failure})
	m := newTestMiner(h)
	m.cfg.ProcessBlock = func(b *btcutil.Block, flags blockchain.BehaviorFlags) (bool, error) {
		_, orphan, err := h.chain.ProcessBlock(b, flags)
		return orphan, err
	}
	hashes, err := m.GenerateNBlocks(1)
	if !errors.Is(err, failure) || len(hashes) != 0 || h.chain.BestSnapshot().Height != 109 {
		t.Fatalf("template failure returned %d hashes, err %v at height %d", len(hashes), err, h.chain.BestSnapshot().Height)
	}
	if m.IsMining() || m.discreteMining {
		t.Fatal("generator still active after template failure")
	}
}

func TestGenerateNBlocksCancellation(t *testing.T) {
	h := setupMinerHarness(t, 1)
	defer h.cleanup()
	m := newTestMiner(h)
	quit := make(chan struct{})
	m.cfg.ProcessBlock = func(b *btcutil.Block, flags blockchain.BehaviorFlags) (bool, error) {
		// There is no worker controller in discrete mode. An update while
		// submitting the last block must not stall shutdown.
		m.SetNumWorkers(2)
		close(quit)
		_, orphan, err := h.chain.ProcessBlock(b, flags)
		return orphan, err
	}
	hashes, err := m.GenerateNBlocksWithCancel(2, quit)
	if !errors.Is(err, context.Canceled) || len(hashes) != 1 || *hashes[0] != h.chain.BestSnapshot().Hash {
		t.Fatalf("cancel during submission returned %d hashes, err %v", len(hashes), err)
	}
	if m.IsMining() || m.NumWorkers() != 2 {
		t.Fatal("unexpected state after cancellation")
	}
	hashes, err = m.GenerateNBlocksWithCancel(1, quit)
	if !errors.Is(err, context.Canceled) || len(hashes) != 0 || m.IsMining() {
		t.Fatalf("pre-cancelled generation returned %d hashes, err %v", len(hashes), err)
	}
}

func TestGenerateNBlocksInputs(t *testing.T) {
	m := New(&Config{})
	if hashes, err := m.GenerateNBlocks(0); err != nil || len(hashes) != 0 || m.IsMining() {
		t.Fatalf("zero count returned %d hashes, err %v", len(hashes), err)
	}
	if _, err := m.GenerateNBlocks(1); err == nil || m.IsMining() {
		t.Fatal("missing payment address accepted")
	}
}
