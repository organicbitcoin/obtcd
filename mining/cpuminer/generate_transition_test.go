// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package cpuminer

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/txscript"
	"github.com/stretchr/testify/require"
)

// Cancellation stops new work but does not undo a submission in progress.
func TestGenerateInFlight(t *testing.T) {
	failure := errors.New("submission failed")
	for _, tc := range []struct {
		name            string
		count           uint32
		reject, wantErr error
		accepted        int
	}{
		{"last accepted", 1, nil, nil, 1},
		{"more requested", 2, nil, context.Canceled, 1},
		{"last rejected", 1, failure, failure, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setupMinerHarness(t, 1)
			defer h.cleanup()
			m := newTestMiner(h)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			submitted := make(chan struct{})
			resume := make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			m.cfg.ProcessBlock = func(b *btcutil.Block, flags blockchain.BehaviorFlags) (bool, error) {
				close(submitted)
				<-resume
				if tc.reject != nil {
					return false, tc.reject
				}
				_, orphan, err := h.chain.ProcessBlock(b, flags)
				return orphan, err
			}
			var hashes []*chainhash.Hash
			var err error
			done := make(chan struct{})
			go func() {
				defer close(done)
				hashes, err = m.GenerateNBlocksWithCancel(tc.count, ctx.Done())
			}()
			// Always release the submission before tearing down the fixture.
			defer func() {
				cancel()
				release()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("generation did not finish during cleanup")
				}
			}()
			select {
			case <-submitted:
			case <-ctx.Done():
				t.Fatal("generation did not reach submission")
			}
			cancel()
			m.Start()
			m.SetNumWorkers(0)
			m.Stop()
			m.SetNumWorkers(2)
			require.True(t, m.IsMining())
			require.EqualValues(t, 2, m.NumWorkers())
			_, busy := m.GenerateNBlocks(1)
			require.ErrorContains(t, busy, "already CPU mining")
			release()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("generation did not return after submission")
			}
			require.ErrorIs(t, err, tc.wantErr)
			require.Len(t, hashes, tc.accepted)
			best := h.chain.BestSnapshot()
			require.EqualValues(t, 1+tc.accepted, best.Height)
			if tc.accepted != 0 {
				require.Equal(t, best.Hash, *hashes[0])
			}
			require.False(t, m.IsMining())
			require.Zero(t, m.HashesPerSecond())
			m.cfg.ProcessBlock = func(b *btcutil.Block, flags blockchain.BehaviorFlags) (bool, error) {
				_, orphan, err := h.chain.ProcessBlock(b, flags)
				return orphan, err
			}
			again, err := m.GenerateNBlocks(1)
			require.NoError(t, err)
			require.Len(t, again, 1)
			require.Equal(t, h.chain.BestSnapshot().Hash, *again[0])
		})
	}
}

type movingSnapshot struct {
	h    *minerHarness
	move func()
}

func (s *movingSnapshot) GetAccumulatorSnapshot() (expiryindex.AccumulatorSnapshot, error) {
	if s.move != nil {
		s.move()
		s.move = nil
	}
	return s.h.reapIndex.GetAccumulatorSnapshot()
}

type movingTxSource struct {
	*staticTxSource
	move func()
}

func (s *movingTxSource) LastUpdated() time.Time {
	if s.move != nil {
		s.move()
		s.move = nil
	}
	return s.staticTxSource.LastUpdated()
}

// Change the chain once during template construction or immediately before
// hashing. In both cases the stale candidate must be retried, never submitted.
func TestGenerateRetriesChangedParent(t *testing.T) {
	for _, phase := range []string{"template", "solve", "cancel before solve"} {
		t.Run(phase, func(t *testing.T) {
			h := setupMinerHarness(t, 109)
			defer h.cleanup()
			move := func() { h.tip = advanceChainNoPoW(t, h, h.tip) }
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if phase == "template" {
				h.generator.SetExpiryCommitmentSource(&movingSnapshot{h, move})
			} else {
				source := &movingTxSource{newStaticTxSource(), move}
				if phase == "cancel before solve" {
					source.move = cancel
				}
				h.generator = mining.NewBlkTmplGenerator(&mining.Policy{BlockMaxWeight: 1_000_000},
					h.params, source, h.chain, blockchain.NewMedianTime(),
					txscript.NewSigCache(100), txscript.NewHashCache(100))
				h.generator.SetExpiryCommitmentSource(h.reapIndex)
				h.generator.SetREAPIndex(h.reapIndex)
			}
			m := newTestMiner(h)
			var submitted []*btcutil.Block
			m.cfg.ProcessBlock = func(b *btcutil.Block, flags blockchain.BehaviorFlags) (bool, error) {
				submitted = append(submitted, b)
				_, orphan, err := h.chain.ProcessBlock(b, flags)
				return orphan, err
			}
			hashes, err := m.GenerateNBlocksWithCancel(1, ctx.Done())
			require.False(t, m.IsMining())
			if phase == "cancel before solve" {
				require.ErrorIs(t, err, context.Canceled)
				require.Empty(t, submitted)
				require.Empty(t, hashes)
				require.EqualValues(t, 109, h.chain.BestSnapshot().Height)
				return
			}
			require.NoError(t, err)
			require.Len(t, submitted, 1)
			require.Len(t, hashes, 1)
			require.Equal(t, *h.tip.Hash(), submitted[0].MsgBlock().Header.PrevBlock)
			require.Equal(t, submitted[0].Hash(), hashes[0])
			require.Equal(t, h.chain.BestSnapshot().Hash, *hashes[0])
			require.EqualValues(t, 111, h.chain.BestSnapshot().Height)
		})
	}
}

// A rollover at the last header nonce can cross the signed integer
// boundary used by the coinbase script or wrap the offset back to zero.
func TestSolveBlockFinalNonce(t *testing.T) {
	for _, tc := range []struct {
		name     string
		offset   uint64
		attempts uint64
	}{
		{"last nonce wins", maxExtraNonce, 1},
		{"offset wraps", maxExtraNonce, 2},
		{"signed boundary", 1 << 63, 1},
		{"cross signed boundary", (1 << 63) - 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setupMinerHarness(t, 1)
			defer h.cleanup()
			tmpl, err := h.generator.NewBlockTemplate(h.minerAddr)
			require.NoError(t, err)
			block := tmpl.Block
			target := blockchain.CompactToBig(block.Header.Bits)
			wins := func(extra uint64, nonce uint32) bool {
				t.Helper()
				require.NoError(t, h.generator.UpdateExtraNonce(block, tmpl.Height, extra))
				block.Header.Nonce = nonce
				hash := block.BlockHash()
				return blockchain.HashToBig(&hash).Cmp(target) <= 0
			}
			// Select a deterministic timestamp with the desired pair of
			// outcomes. The actual solver only performs one or two attempts.
			start := h.tip.MsgBlock().Header.Timestamp.Add(time.Second)
			var found bool
			for i := range 1024 {
				block.Header.Timestamp = start.Add(time.Duration(i) * time.Second)
				final := wins(tc.offset, maxNonce)
				if (tc.attempts == 1 && final) || (tc.attempts == 2 && !final && wins(tc.offset+1, 0)) {
					found = true
					break
				}
			}
			require.True(t, found)
			want := block.BlockHash()
			m := newTestMiner(h)
			m.updateHashes = make(chan uint64, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			require.True(t, m.solveBlockFrom(block, tmpl.Height, &time.Ticker{}, ctx.Done(), tc.offset, maxNonce))
			require.Equal(t, want, block.BlockHash())
			require.Len(t, m.updateHashes, 1)
			require.Equal(t, 2*tc.attempts, <-m.updateHashes)

			active, orphan, err := h.chain.ProcessBlock(btcutil.NewBlock(block), blockchain.BFNone)
			require.NoError(t, err)
			require.True(t, active)
			require.False(t, orphan)
			require.Equal(t, want, h.chain.BestSnapshot().Hash)
		})
	}
}
