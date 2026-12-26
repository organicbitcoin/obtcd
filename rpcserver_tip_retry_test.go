package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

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
	require.Equal(t, maxRPCTipAttempts, calls)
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
	beforeView func() error
}

func (db *previewTipDB) View(fn func(database.Tx) error) error {
	if change := db.beforeView; change != nil {
		db.beforeView = nil
		if err := change(); err != nil {
			return err
		}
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
	db.beforeView = func() error { return s.cfg.Chain.InvalidateBlock(&original.Hash) }
	result, err := handleGetReapPlan(s, &btcjson.GetReapPlanCmd{}, nil)
	require.NoError(t, err)
	plan := result.(*btcjson.GetReapPlanResult)
	require.Equal(t, int32(109), plan.Height)
	require.Equal(t, s.cfg.Chain.BestSnapshot().Hash.String(), plan.ParentHash)
	require.NotEqual(t, original.Hash.String(), plan.ParentHash)
	require.True(t, plan.Enabled)
	require.False(t, plan.Active)
	quit := make(chan struct{})
	close(quit)
	result, err = handleGetReapPlan(s, &btcjson.GetReapPlanCmd{}, quit)
	require.ErrorIs(t, err, ErrClientQuit)
	require.Nil(t, result)
}

// A stale long-poll ID must never return the cached template while its
// replacement changes underneath the generator. Exercise both payout modes.
func TestGBTLongPollTipRetryBudget(t *testing.T) {
	for _, value := range []bool{true, false} {
		for _, changes := range []int{maxRPCTipAttempts - 1, maxRPCTipAttempts} {
			name := fmt.Sprintf("value_%t_changes_%d", value, changes)
			t.Run(name, func(t *testing.T) {
				s, _ := newLimitedGBTServer(t)
				s.gbtValueState = newGbtWorkState(s.cfg.TimeSource)
				s.gbtTxnState = newGbtWorkState(s.cfg.TimeSource)
				closed := make(chan struct{})
				close(closed)
				request := func(id string) (interface{}, error) {
					return handleGetBlockTemplateLongPoll(s, id, value, closed)
				}
				initial, err := request("")
				require.NoError(t, err)
				old := initial.(*btcjson.GetBlockTemplateResult)
				state := s.templateState(value)
				state.Lock()
				wait := state.templateUpdateChan(state.prevHash, state.lastGenerated.UnixNano())
				state.Unlock()
				chain := s.cfg.Chain
				require.NoError(t, chain.InvalidateBlock(&chain.BestSnapshot().Hash))
				calls := 0
				s.cfg.Generator.SetExpiryCommitmentSource(templateSnapshotFunc(func() (expiryindex.AccumulatorSnapshot, error) {
					calls++
					if calls <= changes {
						require.NoError(t, chain.InvalidateBlock(&chain.BestSnapshot().Hash))
					}
					return s.cfg.ExpiryIndex.GetAccumulatorSnapshot()
				}))

				result, err := request(old.LongPollID)
				require.Equal(t, maxRPCTipAttempts, calls)
				if changes == maxRPCTipAttempts {
					require.Nil(t, result)
					var rpcErr *btcjson.RPCError
					require.ErrorAs(t, err, &rpcErr)
					require.Equal(t, btcjson.ErrRPCInternal.Code, rpcErr.Code)
					require.ErrorContains(t, err, "Chain tip changed")
					require.Nil(t, state.prevHash)
					// Once the tip settles the same ID can recover.
					result, err = request(old.LongPollID)
					require.Equal(t, maxRPCTipAttempts+1, calls)
				}
				require.NoError(t, err)
				reply := result.(*btcjson.GetBlockTemplateResult)
				best := chain.BestSnapshot()
				require.Equal(t, best.Hash.String(), reply.PreviousHash)
				require.Equal(t, int64(best.Height+1), reply.Height)
				require.NotEqual(t, old.LongPollID, reply.LongPollID)
				require.NotNil(t, reply.SubmitOld)
				require.False(t, *reply.SubmitOld)
				require.Equal(t, value, reply.CoinbaseValue != nil)
				require.Equal(t, !value, reply.CoinbaseTxn != nil)
				select {
				case <-wait:
				default:
					t.Fatal("old waiter was not released after rebuilding")
				}
				require.Empty(t, state.notifyMap)
			})
		}
	}
}

func TestREAPPreviewRetryBudget(t *testing.T) {
	for _, test := range []struct {
		name    string
		changes int
		sameTip bool
		cancel  bool
	}{
		{"stable index error", 0, false, false},
		{"same hash republished", 1, true, false},
		{"last attempt", maxRPCTipAttempts - 1, false, false},
		{"exhausted", maxRPCTipAttempts, false, false},
		{"cancel between attempts", 1, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := database.Create("ffldb", filepath.Join(t.TempDir(), "preview.db"), chaincfg.ObtcRegTestParams.Net)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, raw.Close()) })
			db := &previewTipDB{DB: raw}
			s := newPreviewOnDB(t, db, 115, 0)
			chain := s.cfg.Chain
			original := chain.BestSnapshot()
			calls := 0
			quit := make(chan struct{})
			fail := errors.New("test index read failure")
			var interrupt func() error
			interrupt = func() error {
				calls++
				if test.changes > 0 {
					tip := chain.BestSnapshot()
					require.NoError(t, chain.InvalidateBlock(&tip.Hash))
					if test.sameTip {
						require.NoError(t, chain.ReconsiderBlock(&tip.Hash))
					}
				}
				if test.cancel {
					close(quit)
				} else if calls < test.changes {
					db.beforeView = interrupt
				}
				return fail
			}
			db.beforeView = interrupt
			preview := func() (interface{}, error) {
				return handleGetReapPlan(s, &btcjson.GetReapPlanCmd{}, quit)
			}
			result, err := preview()
			require.Equal(t, max(1, test.changes), calls)
			switch {
			case test.cancel:
				require.ErrorIs(t, err, ErrClientQuit)
				require.Nil(t, result)
				return
			case test.changes == 0:
				require.ErrorContains(t, err, fail.Error())
				require.Nil(t, result)
				return
			case test.changes == maxRPCTipAttempts:
				var rpcErr *btcjson.RPCError
				require.ErrorAs(t, err, &rpcErr)
				require.Equal(t, btcjson.ErrRPCInternal.Code, rpcErr.Code)
				require.ErrorContains(t, err, "chain tip changed")
				require.Nil(t, result)
				result, err = preview()
			}
			require.NoError(t, err)
			best := chain.BestSnapshot()
			require.NotSame(t, original, best)
			if test.sameTip {
				require.Equal(t, original.Hash, best.Hash)
			}
			plan := result.(*btcjson.GetReapPlanResult)
			require.Equal(t, best.Height+1, plan.Height)
			require.True(t, plan.Active)
			stable, err := preview()
			require.NoError(t, err)
			require.Equal(t, plan, stable)
		})
	}
}

func TestListExpiringTipRetry(t *testing.T) {
	for _, test := range []struct {
		name    string
		changes int
		cancel  bool
	}{
		{"one rollback", 1, false},
		{"last attempt", maxRPCTipAttempts - 1, false},
		{"exhausted", maxRPCTipAttempts, false},
		{"cancelled", 1, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := database.Create("ffldb", filepath.Join(t.TempDir(), "expiry.db"), chaincfg.ObtcRegTestParams.Net)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, raw.Close()) })
			db := &previewTipDB{DB: raw}
			s := newPreviewOnDB(t, db, 10, 3)
			chain := s.cfg.Chain
			quit := make(chan struct{})
			calls := 0
			var move func() error
			move = func() error {
				calls++
				require.NoError(t, chain.InvalidateBlock(&chain.BestSnapshot().Hash))
				if test.cancel {
					close(quit)
				} else if calls < test.changes {
					db.beforeView = move
				}
				return nil
			}
			db.beforeView = move
			query := func() (interface{}, error) {
				return handleListExpiring(s, &btcjson.ListExpiringCmd{}, quit)
			}
			result, err := query()
			require.Equal(t, test.changes, calls)
			if test.cancel {
				require.ErrorIs(t, err, ErrClientQuit)
				require.Nil(t, result)
				return
			}
			if test.changes == maxRPCTipAttempts {
				require.ErrorContains(t, err, "chain tip changed")
				require.Nil(t, result)
				result, err = query()
			}
			require.NoError(t, err)
			page := result.(*btcjson.ListExpiringResult)
			best := chain.BestSnapshot()
			require.Equal(t, best.Hash.String(), page.TipHash)
			require.Equal(t, best.Height, page.StartHeight)
			require.NotEmpty(t, page.ExpiringUTXOs)
			for _, row := range page.ExpiringUTXOs {
				require.Equal(t, int64(row.ExpiryHeight)-int64(best.Height), row.BlocksToExpiry)
			}
			stable, err := query()
			require.NoError(t, err)
			require.Equal(t, result, stable)
		})
	}
}

// A read failure after a tip notification must release the waiter without
// serving the old template. The same client ID can retry once the data is
// available again.
func TestGBTLongPollReadRetry(t *testing.T) {
	for _, value := range []bool{true, false} {
		t.Run(fmt.Sprintf("value_%t", value), func(t *testing.T) {
			s, _ := newLimitedGBTServer(t)
			s.gbtValueState = newGbtWorkState(s.cfg.TimeSource)
			s.gbtTxnState = newGbtWorkState(s.cfg.TimeSource)
			s.cfg.SyncMgr = currentGBTChain{}
			state := s.templateState(value)
			req := &btcjson.TemplateRequest{}
			if !value {
				req.Capabilities = []string{"coinbasetxn"}
			}
			first, err := handleGetBlockTemplateRequest(s, req, nil)
			require.NoError(t, err)
			old := first.(*btcjson.GetBlockTemplateResult)
			req.LongPollID = old.LongPollID
			readErr := database.Error{ErrorCode: database.ErrDriverSpecific,
				Description: "temporarily unavailable expiry snapshot"}
			s.cfg.Generator.SetExpiryCommitmentSource(templateSnapshotFunc(func() (expiryindex.AccumulatorSnapshot, error) {
				return expiryindex.AccumulatorSnapshot{}, readErr
			}))

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			done := make(chan struct{})
			defer func() { cancel(); <-done }()
			var response interface{}
			var pollErr error
			go func() {
				defer close(done)
				response, pollErr = handleGetBlockTemplateRequest(s, req, ctx.Done())
			}()
			require.Eventually(t, func() bool {
				state.Lock()
				defer state.Unlock()
				return len(state.notifyMap) == 1
			}, 2*time.Second, time.Millisecond)
			chain := s.cfg.Chain
			require.NoError(t, chain.InvalidateBlock(&chain.BestSnapshot().Hash))
			state.notifyTipChanged(chain)
			<-done
			require.Nil(t, response)
			requireQueryCode(t, pollErr, btcjson.ErrRPCInternal.Code)
			require.ErrorContains(t, pollErr, readErr.Description)
			require.Nil(t, state.prevHash)
			require.Empty(t, state.notifyMap)

			s.cfg.Generator.SetExpiryCommitmentSource(s.cfg.ExpiryIndex)
			result, err := handleGetBlockTemplateRequest(s, req, ctx.Done())
			require.NoError(t, err)
			reply := result.(*btcjson.GetBlockTemplateResult)
			require.Equal(t, chain.BestSnapshot().Hash.String(), reply.PreviousHash)
			require.NotEqual(t, old.PreviousHash, reply.PreviousHash)
			require.NotEqual(t, old.LongPollID, reply.LongPollID)
			require.NotNil(t, reply.SubmitOld)
			require.False(t, *reply.SubmitOld)
			require.Equal(t, value, reply.CoinbaseValue != nil)
			require.Equal(t, !value, reply.CoinbaseTxn != nil)
		})
	}
}
