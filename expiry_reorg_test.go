// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"math"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Use two independent databases with the same common chain. The second
// generator supplies commitments and REAPs from the actual side-branch state.
func expiryFork(t *testing.T, height int32) (*rpcServer, *rpcServer) {
	t.Helper()
	main := newPreviewRPC(t, height, 4)
	return main, mirrorExpiryChain(t, main)
}

func mirrorExpiryChain(t *testing.T, main *rpcServer) *rpcServer {
	t.Helper()
	fork := newPreviewRPC(t, 0, 0)
	height := main.cfg.Chain.BestSnapshot().Height
	for h := int32(1); h <= height; h++ {
		block, err := main.cfg.Chain.BlockByHeight(h)
		require.NoError(t, err)
		processExpiryBlock(t, fork, block.MsgBlock(), true)
	}
	return fork
}

func processExpiryBlock(t *testing.T, s *rpcServer, msg *wire.MsgBlock, best bool) {
	t.Helper()
	accepted, orphan, err := s.cfg.Chain.ProcessBlock(btcutil.NewBlock(msg.Copy()), blockchain.BFNoPoWCheck)
	require.NoError(t, err)
	require.False(t, orphan)
	require.Equal(t, best, accepted)
}

func extendExpiryBranch(t *testing.T, s *rpcServer, nonce uint64) *wire.MsgBlock {
	t.Helper()
	tmpl, err := s.cfg.Generator.NewBlockTemplate(nil)
	require.NoError(t, err)
	require.NoError(t, s.cfg.Generator.UpdateExtraNonce(tmpl.Block, tmpl.Height, nonce))
	processExpiryBlock(t, s, tmpl.Block, true)
	return tmpl.Block
}

type expiryForkState struct {
	Snapshot   expiryindex.AccumulatorSnapshot
	Stats      expiryindex.ExpiryIndexStats
	Candidates []blockchain.ReapPrefixCandidate
}

func readExpiryForkState(t *testing.T, s *rpcServer) expiryForkState {
	t.Helper()
	state := readExpiryIndexState(t, s.cfg.ExpiryIndex)
	best := s.cfg.Chain.BestSnapshot()
	require.Equal(t, best.Height, state.Snapshot.TipHeight)
	require.Equal(t, best.Hash, state.Snapshot.TipHash)
	return state
}

func readExpiryIndexState(t *testing.T, idx *expiryindex.ExpiryIndex) expiryForkState {
	t.Helper()
	snap, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	stats, err := idx.GetStats()
	require.NoError(t, err)
	audit, err := idx.AuditStats()
	require.NoError(t, err)
	require.Equal(t, audit, stats)
	rows, err := idx.ReapPrefixCandidates(math.MaxInt32, stats.TotalUTXOs+1)
	require.NoError(t, err)
	require.EqualValues(t, stats.TotalUTXOs, len(rows))
	return expiryForkState{snap, *stats, rows}
}

func TestExpiryReorgRejectedBranchPreservesTip(t *testing.T) {
	for _, tc := range []struct {
		name       string
		forkHeight int32
		invalid    int
		code       blockchain.ErrorCode
	}{
		{"activation", 109, 0, blockchain.ErrBadExpiryCommitmentMismatch},
		{"middle", 109, 1, blockchain.ErrBadExpiryCommitmentMismatch},
		{"last", 109, 2, blockchain.ErrBadExpiryCommitmentMismatch},
		{"after REAP", 144, 1, blockchain.ErrBadExpiryCommitmentMismatch},
		{"non-prefix REAP", 142, 2, blockchain.ErrBadReapPrefix},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, fork := expiryFork(t, tc.forkHeight)
			extendExpiryBranch(t, s, 1)
			old := extendExpiryBranch(t, s, 2)
			before := readExpiryForkState(t, s)
			var events []blockchain.NotificationType
			s.cfg.Chain.Subscribe(func(n *blockchain.Notification) {
				if n.Type == blockchain.NTBlockConnected || n.Type == blockchain.NTBlockDisconnected {
					events = append(events, n.Type)
				}
			})
			prev := fork.cfg.Chain.BestSnapshot().Hash
			for i := 0; i < 3; i++ {
				template, err := fork.cfg.Generator.NewBlockTemplate(nil)
				require.NoError(t, err)
				original := template.Block
				require.NoError(t, fork.cfg.Generator.UpdateExtraNonce(original, template.Height, 100+uint64(i)))
				msg := original.Copy()
				msg.Header.PrevBlock = prev
				if i == tc.invalid {
					if tc.code == blockchain.ErrBadReapPrefix {
						// Keep a valid refund, marker, and tax for the subset. Only the
						// global prefix is wrong. The first input is one satoshi of dust.
						require.Len(t, msg.Transactions, 2)
						tx := msg.Transactions[1]
						require.Len(t, tx.TxIn, 4)
						view, err := fork.cfg.Chain.FetchUtxoView(btcutil.NewTx(tx))
						require.NoError(t, err)
						plan := reap.REAPPlan{Height: template.Height}
						for _, in := range tx.TxIn[1:] {
							plan.Inputs = append(plan.Inputs, in.PreviousOutPoint)
						}
						p := reap.DefaultREAPParamsForNet(fork.cfg.ChainParams, reap.SortModeStrict)
						msg.Transactions[1], err = reap.BuildBlueprint(plan, view, p)
						require.NoError(t, err)
						msg.Transactions[0].TxOut[0].Value--
					} else {
						cb := msg.Transactions[0]
						require.Equal(t, 1, expiryindex.CountExpiryCommitments(btcutil.NewTx(cb)))
						for _, out := range cb.TxOut {
							if len(out.PkScript) == expiryindex.ExpiryCommitmentScriptLen {
								out.PkScript[7] ^= 1
							}
						}
					}
					msg.Header.MerkleRoot = blockchain.CalcMerkleRoot(btcutil.NewBlock(msg).Transactions(), false)
				}
				prev = msg.BlockHash()
				if i < 2 {
					processExpiryBlock(t, fork, original, true)
					processExpiryBlock(t, s, msg, false)
					continue
				}
				_, _, err = s.cfg.Chain.ProcessBlock(btcutil.NewBlock(msg), blockchain.BFNoPoWCheck)
				var rule blockchain.RuleError
				require.ErrorAs(t, err, &rule)
				require.Equal(t, tc.code, rule.ErrorCode, "%v", err)
			}
			require.Equal(t, before.Snapshot.TipHeight, s.cfg.Chain.BestSnapshot().Height, "chain events %v", events)
			require.Empty(t, events)
			require.Equal(t, before, readExpiryForkState(t, s))
			require.True(t, s.cfg.Chain.MainChainHasBlock(&before.Snapshot.TipHash))
			entry, err := s.cfg.Chain.FetchUtxoEntry(wire.OutPoint{Hash: old.Transactions[0].TxHash()})
			require.NoError(t, err)
			require.NotNil(t, entry)
			require.False(t, entry.IsSpent())
			tips := make(map[chainhash.Hash]blockchain.TipStatus)
			for _, tip := range s.cfg.Chain.ChainTips() {
				tips[tip.BlockHash] = tip.Status
			}
			require.Equal(t, blockchain.StatusInvalid, tips[prev])
			_, err = s.cfg.Chain.HeightToHashRange(tc.forkHeight+1, &prev, 3)
			require.ErrorContains(t, err, "not yet validated")
			// A later valid extension of the untouched chain still works.
			extendExpiryBranch(t, s, 303)
			require.Equal(t, before.Snapshot.TipHeight+1, readExpiryForkState(t, s).Snapshot.TipHeight)
		})
	}
}

func TestExpiryReorgValidForkMatchesIndependentChain(t *testing.T) {
	// Cross both activation and the first expiry. Later blocks consume
	// outputs made by earlier blocks on the replacement branch.
	s, fork := expiryFork(t, 108)
	const depth = 150
	for i := 0; i < depth; i++ {
		extendExpiryBranch(t, s, 1)
	}
	old := readExpiryForkState(t, s)
	var first chainhash.Hash
	for i := 0; i <= depth; i++ {
		msg := extendExpiryBranch(t, fork, 2)
		processExpiryBlock(t, s, msg, i == depth)
		if i == 0 {
			first = msg.BlockHash()
		}
	}
	require.Equal(t, readExpiryForkState(t, fork), readExpiryForkState(t, s))
	require.NoError(t, s.cfg.Chain.InvalidateBlock(&first))
	require.Equal(t, old, readExpiryForkState(t, s))

	// Shutdown during reconsideration must return a local error. It
	// must not discard the current branch or poison the replacement.
	interrupt := make(chan struct{})
	close(interrupt)
	s.cfg.ExpiryIndex.SetInterrupt(interrupt)
	err := s.cfg.Chain.ReconsiderBlock(&first)
	require.ErrorContains(t, err, "interrupted")
	require.Equal(t, old, readExpiryForkState(t, s))
	s.cfg.ExpiryIndex.SetInterrupt(nil)
	require.NoError(t, s.cfg.Chain.ReconsiderBlock(&first))
	require.Equal(t, readExpiryForkState(t, fork), readExpiryForkState(t, s))
}

func TestExpiryReorgInterruptedInvalidation(t *testing.T) {
	s := newPreviewRPC(t, 145, 0)
	before := readExpiryForkState(t, s)
	root, err := s.cfg.Chain.BlockByHeight(110)
	require.NoError(t, err)
	stop := make(chan struct{})
	close(stop)
	s.cfg.ExpiryIndex.SetInterrupt(stop)
	require.ErrorContains(t, s.cfg.Chain.InvalidateBlock(root.Hash()), "interrupted")
	s.cfg.ExpiryIndex.SetInterrupt(nil)
	require.Equal(t, before, readExpiryForkState(t, s))
	require.NoError(t, s.cfg.Chain.InvalidateBlock(root.Hash()))
	require.EqualValues(t, 109, readExpiryForkState(t, s).Snapshot.TipHeight)
	require.NoError(t, s.cfg.Chain.ReconsiderBlock(root.Hash()))
	require.Equal(t, before, readExpiryForkState(t, s))
}

func expiryPages(t *testing.T, s *rpcServer, from, to uint64) []expiryindex.ExpiringAmount {
	t.Helper()
	index := s.cfg.ExpiryIndex
	best := s.cfg.Chain.BestSnapshot()
	var rows []expiryindex.ExpiringAmount
	var after *wire.OutPoint
	for {
		page, more, err := index.ScanExpiringUTXOsWithAmounts(from, to, 7, after, best.Hash)
		require.NoError(t, err)
		rows = append(rows, page...)
		require.LessOrEqual(t, len(rows), 1000, "fixture must make forward progress")
		if !more {
			return rows
		}
		require.NotEmpty(t, page)
		last := &page[len(page)-1]
		from, after = last.ExpiryKey, &last.OutPoint
	}
}

// Exercise the same reset and startup calls as --reindex-expiry, on a
// closed node. Compare each page and both sides of the expiry boundary
// against a node that never saw the abandoned branch.
func TestExpiryReorgRestartAndExplicitRebuild(t *testing.T) {
	for _, flush := range []bool{false, true} {
		name := "replay"
		if flush {
			name = "flushed"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "restart")
			net := chaincfg.ObtcRegTestParams.Net
			db, err := database.Create("ffldb", path, net)
			require.NoError(t, err)
			t.Cleanup(func() {
				if db != nil {
					require.NoError(t, db.Close())
				}
			})
			s := newPreviewOnDB(t, db, 140, 12)
			fork := mirrorExpiryChain(t, s)
			for i := 0; i < 8; i++ {
				extendExpiryBranch(t, s, 30)
			}
			for i := 0; i <= 8; i++ {
				processExpiryBlock(t, s, extendExpiryBranch(t, fork, 31), i == 8)
			}
			want := readExpiryForkState(t, fork)
			height := uint64(want.Snapshot.TipHeight)
			// At the next block another group is eligible for REAP.
			expired := expiryPages(t, fork, 0, height+1)
			active := expiryPages(t, fork, height+2, ^uint64(0))
			require.NotEmpty(t, expired)
			require.NotEmpty(t, active)
			require.Equal(t, want.Stats.TotalUTXOs, len(expired)+len(active))
			check := func(node *rpcServer) {
				t.Helper()
				require.Equal(t, want, readExpiryForkState(t, node))
				require.Equal(t, expired, expiryPages(t, node, 0, height+1))
				require.Equal(t, active, expiryPages(t, node, height+2, ^uint64(0)))
			}
			check(s)
			if flush {
				require.NoError(t, s.cfg.Chain.FlushUtxoCache(blockchain.FlushRequired))
			}
			before, err := blockchain.BestSnapshotFromDB(db)
			require.NoError(t, err)
			require.NotNil(t, before.UTXOStateHash)
			require.Equal(t, flush, *before.UTXOStateHash == before.Hash)
			for _, reset := range []bool{true, false} {
				require.NoError(t, db.Close())
				db, err = database.Open("ffldb", path, net)
				require.NoError(t, err)
				if reset {
					require.NoError(t, expiryindex.ReindexExpiryIndex(db))
				}
				s = newPreviewOnDB(t, db, 0, 0)
				check(s)
			}
			msg := extendExpiryBranch(t, fork, 32)
			processExpiryBlock(t, s, msg, true)
			require.Equal(t, readExpiryForkState(t, fork), readExpiryForkState(t, s))
		})
	}
}
