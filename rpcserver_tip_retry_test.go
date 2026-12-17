package main

import (
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

type templateSnapshotFunc func() (expiryindex.AccumulatorSnapshot, error)

func (f templateSnapshotFunc) GetAccumulatorSnapshot() (expiryindex.AccumulatorSnapshot, error) {
	return f()
}

func TestTemplateDuringTipChange(t *testing.T) {
	s := newPreviewRPC(t, 111, 0)
	original := s.cfg.Chain.BestSnapshot()
	calls := 0
	s.cfg.Generator.SetExpiryCommitmentSource(templateSnapshotFunc(func() (expiryindex.AccumulatorSnapshot, error) {
		calls++
		if calls == 1 {
			require.NoError(t, s.cfg.Chain.InvalidateBlock(&original.Hash))
		}
		return s.cfg.ExpiryIndex.GetAccumulatorSnapshot()
	}))
	state := newGbtWorkState(s.cfg.TimeSource)
	require.NoError(t, state.updateBlockTemplate(s, true))
	best := s.cfg.Chain.BestSnapshot()
	require.Equal(t, 2, calls)
	require.Equal(t, best.Hash, state.template.Block.Header.PrevBlock)
	require.Equal(t, best.Height+1, state.template.Height)
}

func TestTemplateDoesNotRetryIndexDrift(t *testing.T) {
	s := newPreviewRPC(t, 110, 0)
	calls := 0
	s.cfg.Generator.SetExpiryCommitmentSource(templateSnapshotFunc(func() (expiryindex.AccumulatorSnapshot, error) {
		calls++
		snapshot, err := s.cfg.ExpiryIndex.GetAccumulatorSnapshot()
		snapshot.TipHeight--
		return snapshot, err
	}))
	state := newGbtWorkState(s.cfg.TimeSource)
	require.ErrorContains(t, state.updateBlockTemplate(s, true), "out of sync")
	require.Equal(t, 1, calls)
	require.Nil(t, state.prevHash)
}

func TestTemplateBoundsTipRetries(t *testing.T) {
	s := newPreviewRPC(t, 115, 0)
	calls := 0
	s.cfg.Generator.SetExpiryCommitmentSource(templateSnapshotFunc(func() (expiryindex.AccumulatorSnapshot, error) {
		calls++
		best := s.cfg.Chain.BestSnapshot()
		require.NoError(t, s.cfg.Chain.InvalidateBlock(&best.Hash))
		return s.cfg.ExpiryIndex.GetAccumulatorSnapshot()
	}))
	state := newGbtWorkState(s.cfg.TimeSource)
	require.ErrorContains(t, state.updateBlockTemplate(s, true), "Chain tip changed")
	require.Equal(t, maxMiningTipAttempts, calls)
	require.Nil(t, state.prevHash)
}

func TestMiningTipDuringManualBranchChange(t *testing.T) {
	s := newPreviewRPC(t, 111, 0)
	fork, err := s.cfg.Chain.BlockHashByHeight(110)
	require.NoError(t, err)
	notifications := 0
	s.cfg.Chain.Subscribe(func(n *blockchain.Notification) {
		if n.Type != blockchain.NTBlockConnected && n.Type != blockchain.NTBlockDisconnected {
			return
		}
		notifications++
		if s.branchChange.TryLock() {
			s.branchChange.Unlock()
			t.Error("manual transition exposed an intermediate mining tip")
		}
	})
	_, err = handleInvalidateBlock(s, btcjson.NewInvalidateBlockCmd(fork.String()), nil)
	require.NoError(t, err)
	require.Equal(t, int32(109), s.miningTip().Height)
	_, err = handleReconsiderBlock(s, btcjson.NewReconsiderBlockCmd(fork.String()), nil)
	require.NoError(t, err)
	require.Equal(t, int32(111), s.miningTip().Height)
	require.Equal(t, 4, notifications)
}

type previewTipDB struct {
	database.DB
	beforeView func()
}

func (db *previewTipDB) View(fn func(database.Tx) error) error {
	if change := db.beforeView; change != nil {
		db.beforeView = nil
		change()
	}
	return db.DB.View(fn)
}

func TestREAPPreviewDuringTipChange(t *testing.T) {
	raw, err := database.Create("ffldb", filepath.Join(t.TempDir(), "preview.db"), chaincfg.ObtcRegTestParams.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	db := &previewTipDB{DB: raw}
	s := newPreviewOnDB(t, db, 109, 0)
	original := s.cfg.Chain.BestSnapshot()
	// The first index read moves back across the activation boundary.
	db.beforeView = func() { require.NoError(t, s.cfg.Chain.InvalidateBlock(&original.Hash)) }
	result, err := handleGetReapPlan(s, &btcjson.GetReapPlanCmd{}, nil)
	require.NoError(t, err)
	plan := result.(*btcjson.GetReapPlanResult)
	require.Equal(t, int32(109), plan.Height)
	require.True(t, plan.Enabled)
	require.False(t, plan.Active)
	quit := make(chan struct{})
	close(quit)
	result, err = handleGetReapPlan(s, &btcjson.GetReapPlanCmd{}, quit)
	require.ErrorIs(t, err, ErrClientQuit)
	require.Nil(t, result)
}
