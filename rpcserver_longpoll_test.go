// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/txscript"
	"github.com/stretchr/testify/require"
)

// Each request reads the transaction source while holding its mode's lock.
// Use that observation as a barrier so no client can miss the transition
// simply because the test changed the tip before it requested work.
type longPollSource struct {
	emptyRPCTxSource
	reads   atomic.Int32
	updated atomic.Int64
}

func (s *longPollSource) LastUpdated() time.Time {
	updated := s.updated.Load()
	s.reads.Add(1)
	return time.Unix(0, updated)
}

func newLongPollRPC(t *testing.T) (*rpcServer, *longPollSource) {
	t.Helper()
	fixture := newPreviewRPC(t, 1, 0)
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), fixture.cfg.ChainParams)
	require.NoError(t, err)
	saved := cfg
	t.Cleanup(func() { cfg = saved })
	cfg = &config{ObtcRegTest: true, miningAddrs: []btcutil.Address{addr}}
	source := new(longPollSource)
	fixture.cfg.Generator = mining.NewBlkTmplGenerator(&mining.Policy{BlockMaxWeight: defaultBlockMaxWeight},
		fixture.cfg.ChainParams, source, fixture.cfg.Chain, fixture.cfg.TimeSource,
		txscript.NewSigCache(100), txscript.NewHashCache(100))
	fixture.cfg.SyncMgr = currentGBTChain{}
	s, err := newRPCServer(&fixture.cfg)
	require.NoError(t, err)
	s.ntfnMgr.Shutdown()
	return s, source
}

func TestGBTLongPollFanout(t *testing.T) {
	for _, step := range []string{"connect", "disconnect", "reconnect"} {
		t.Run(step, func(t *testing.T) {
			s, source := newLongPollRPC(t)
			chain := s.cfg.Chain
			tip := chain.BestSnapshot().Hash
			if step == "reconnect" {
				require.NoError(t, chain.InvalidateBlock(&tip))
			}
			var wg sync.WaitGroup
			defer wg.Wait()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			type response struct {
				result interface{}
				err    error
			}
			type poll struct {
				value  bool
				id     string
				done   chan response
				cancel context.CancelFunc
			}
			var polls []poll
			for _, mode := range []string{"coinbasevalue", "coinbasetxn"} {
				request := &btcjson.TemplateRequest{Capabilities: []string{mode}}
				initial, err := handleGetBlockTemplate(s, btcjson.NewGetBlockTemplateCmd(request), ctx.Done())
				require.NoError(t, err)
				id := initial.(*btcjson.GetBlockTemplateResult).LongPollID
				for range 3 {
					child, stop := context.WithCancel(ctx)
					p := poll{mode == "coinbasevalue", id, make(chan response, 1), stop}
					polls = append(polls, p)
					req := btcjson.NewGetBlockTemplateCmd(&btcjson.TemplateRequest{
						Capabilities: []string{mode}, LongPollID: id,
					})
					wg.Add(1)
					go func() {
						defer wg.Done()
						work, err := handleGetBlockTemplate(s, req, child.Done())
						p.done <- response{work, err}
					}()
				}
			}

			// The six waiters and two initial requests have each looked
			// up the source. Lock both states to finish their registrations.
			require.Eventually(t, func() bool { return source.reads.Load() >= 8 }, 2*time.Second, time.Millisecond)
			for _, value := range []bool{true, false} {
				state := s.templateState(value)
				state.Lock()
				wait := state.notifyMap[*state.prevHash][state.lastGenerated.UnixNano()]
				state.Unlock()
				require.NotNil(t, wait)
			}
			for i, p := range polls {
				if i%3 == 0 {
					p.cancel()
					got := <-p.done
					require.ErrorIs(t, got.err, ErrClientQuit)
					require.Nil(t, got.result)
				} else {
					require.Empty(t, p.done)
				}
			}
			switch step {
			case "connect":
				extendExpiryBranch(t, s, 18)
			case "disconnect":
				require.NoError(t, chain.InvalidateBlock(&tip))
			case "reconnect":
				require.NoError(t, chain.ReconsiderBlock(&tip))
			}
			best := chain.BestSnapshot()
			ids := make(map[bool]string)
			for i, p := range polls {
				if i%3 == 0 {
					continue
				}
				got := <-p.done
				require.NoError(t, got.err)
				work := got.result.(*btcjson.GetBlockTemplateResult)
				require.Equal(t, best.Hash.String(), work.PreviousHash)
				require.EqualValues(t, best.Height+1, work.Height)
				require.Equal(t, p.value, work.CoinbaseValue != nil)
				require.Equal(t, !p.value, work.CoinbaseTxn != nil)
				require.NotNil(t, work.SubmitOld)
				require.False(t, *work.SubmitOld)
				require.NotEqual(t, p.id, work.LongPollID)
				if id, ok := ids[p.value]; ok {
					require.Equal(t, id, work.LongPollID)
				}
				ids[p.value] = work.LongPollID
			}
			require.NotEqual(t, ids[true], ids[false])
			for _, value := range []bool{true, false} {
				state := s.templateState(value)
				state.Lock()
				n := len(state.notifyMap)
				state.Unlock()
				require.Zero(t, n)
			}
		})
	}
}

func TestGBTLongPollIDs(t *testing.T) {
	s, _ := newLongPollRPC(t)
	closed := make(chan struct{})
	close(closed)
	initial, err := handleGetBlockTemplate(s, btcjson.NewGetBlockTemplateCmd(nil), closed)
	require.NoError(t, err)
	value := initial.(*btcjson.GetBlockTemplateResult)
	parent, generation, err := decodeTemplateID(value.LongPollID, true)
	require.NoError(t, err)
	same := encodeTemplateID(parent, time.Unix(0, generation-1), true)
	other := encodeTemplateID(&chainhash.Hash{0xdd}, time.Unix(0, generation), true)
	yes, no := true, false
	for _, tc := range []struct {
		name, id string
		submit   *bool
	}{
		{"stale work on same parent", same, &yes},
		{"new parent", other, &no},
		{"other payout mode", encodeTemplateID(parent, time.Unix(0, generation), false), nil},
		{"legacy id", parent.String() + "-123", nil},
		{"invalid hash", "zz-123-true", nil},
		{"invalid generation", parent.String() + "-nan-true", nil},
		{"generation overflow", parent.String() + "-9223372036854775808-true", nil},
		{"extra field", value.LongPollID + "-extra", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &btcjson.TemplateRequest{Mode: "template", LongPollID: tc.id,
				Capabilities: []string{"coinbasetxn", "coinbasevalue"}}
			got, err := handleGetBlockTemplate(s, btcjson.NewGetBlockTemplateCmd(request), closed)
			require.NoError(t, err)
			work := got.(*btcjson.GetBlockTemplateResult)
			require.Equal(t, value.LongPollID, work.LongPollID)
			require.Equal(t, tc.submit, work.SubmitOld)
			require.Equal(t, value.CoinbaseValue, work.CoinbaseValue)
			require.Nil(t, work.CoinbaseTxn)
			require.Empty(t, s.gbtValueState.notifyMap)
		})
	}
}

func TestGBTLongPollCutoff(t *testing.T) {
	state := newGbtWorkState(nil)
	state.Lock()
	defer state.Unlock()
	current, stale := chainhash.Hash{1}, chainhash.Hash{2}
	cutoff := time.Unix(100, 42)
	gen := cutoff.UnixNano()
	old := state.templateUpdateChan(&current, gen-1)
	same := state.templateUpdateChan(&current, gen)
	newer := state.templateUpdateChan(&current, gen+1)
	other := state.templateUpdateChan(&stale, gen+1)
	require.True(t, same == state.templateUpdateChan(&current, gen))
	closed := func(c chan struct{}) bool {
		select {
		case <-c:
			return true
		default:
			return false
		}
	}
	// A tip notification alone must not expire work on the same parent.
	state.notifyLongPollers(&current, time.Time{})
	require.True(t, closed(other))
	require.False(t, closed(old))
	require.Len(t, state.notifyMap, 1)

	// Compare nanoseconds strictly, even for callbacks arriving out of order.
	state.notifyLongPollers(&current, cutoff)
	state.notifyLongPollers(&current, cutoff.Add(-time.Nanosecond))
	require.True(t, closed(old))
	require.False(t, closed(same))
	require.False(t, closed(newer))
	require.Len(t, state.notifyMap[current], 2)
	state.notifyLongPollers(&current, cutoff.Add(2*time.Nanosecond))
	require.True(t, closed(same))
	require.True(t, closed(newer))
	require.Empty(t, state.notifyMap)
}

type noGBTPeers struct{ rpcserverConnManager }

func (noGBTPeers) ConnectedCount() int32 { return 0 }

type syncingGBTChain struct{ rpcserverSyncManager }

func (syncingGBTChain) IsCurrent() bool { return false }

func TestGBTRejectedRequests(t *testing.T) {
	s, _ := newLongPollRPC(t)
	check := func(req *btcjson.TemplateRequest, code btcjson.RPCErrorCode) {
		t.Helper()
		_, err := handleGetBlockTemplate(s, btcjson.NewGetBlockTemplateCmd(req), nil)
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, code, rpcErr.Code)
		require.Nil(t, s.gbtValueState.template)
		require.Nil(t, s.gbtTxnState.template)
	}
	check(&btcjson.TemplateRequest{Mode: "unknown"}, btcjson.ErrRPCInvalidParameter)
	check(&btcjson.TemplateRequest{Mode: "proposal"}, btcjson.ErrRPCType)
	cfg.miningAddrs = nil
	check(&btcjson.TemplateRequest{Capabilities: []string{"coinbasetxn"}}, btcjson.ErrRPCInternal.Code)
	s.cfg.SyncMgr = syncingGBTChain{}
	check(nil, btcjson.ErrRPCClientInInitialDownload)
	cfg.ObtcRegTest = false
	s.cfg.ConnMgr = noGBTPeers{}
	check(nil, btcjson.ErrRPCClientNotConnected)
}

// A long poll has one deadline check. If that check finds no changes, a
// single later pool notification still needs to wake it on the same tip.
func TestGBTLongPollAfterDeadline(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset time.Duration
	}{
		{"normal", time.Minute},
		{"equal wall time", 0},
		{"clock stepped back", -time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, source := newLongPollRPC(t)
			state := s.gbtValueState
			state.Lock()
			if err := state.updateBlockTemplate(s, true); err != nil {
				state.Unlock()
				t.Fatal(err)
			}
			generated := time.Now().Add(-(gbtRegenerateSeconds + 1) * time.Second)
			state.lastGenerated = generated
			state.regenerateAt = generated.Add(gbtRegenerateSeconds * time.Second)
			id := encodeTemplateID(state.prevHash, state.lastGenerated, true)
			state.Unlock()
			start := source.reads.Load()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			done := make(chan struct{})
			defer func() { cancel(); <-done }()
			var result interface{}
			var pollErr error
			go func() {
				defer close(done)
				result, pollErr = handleGetBlockTemplateLongPoll(s, id, true, ctx.Done())
			}()
			// One read during registration and one by the expired timer. Both
			// observed the unchanged pool before we publish the update below.
			require.Eventually(t, func() bool { return source.reads.Load() >= start+2 }, 2*time.Second, time.Millisecond)
			select {
			case <-done:
				t.Fatal("deadline alone returned unchanged work")
			default:
			}
			// A clock correction can place a newer pool update at or
			// before the wall time stamped on an existing template.
			updated := generated.Add(tc.offset)
			source.updated.Store(updated.UnixNano())
			state.NotifyMempoolTx(updated)
			<-done
			require.NoError(t, pollErr)
			work := result.(*btcjson.GetBlockTemplateResult)
			require.NotEqual(t, id, work.LongPollID)
			require.NotNil(t, work.SubmitOld)
			require.True(t, *work.SubmitOld)
			require.Equal(t, s.cfg.Chain.BestSnapshot().Hash.String(), work.PreviousHash)
		})
	}
}

// A template can become too far ahead of the adjusted clock while a
// client waits for a new parent. Every path out of long polling must
// reject that work and leave the template lock available for a retry.
func TestGBTLongPollClockRecovery(t *testing.T) {
	s, _ := newLongPollRPC(t)
	state := s.gbtValueState
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	request := func(id string) (interface{}, error) {
		return handleGetBlockTemplateRequest(s, &btcjson.TemplateRequest{LongPollID: id}, ctx.Done())
	}
	initial, err := request("")
	require.NoError(t, err)
	id := initial.(*btcjson.GetBlockTemplateResult).LongPollID
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	var result interface{}
	var pollErr error
	go func() {
		defer close(done)
		result, pollErr = request(id)
	}()
	require.Eventually(t, func() bool {
		state.Lock()
		defer state.Unlock()
		return len(state.notifyMap) == 1
	}, 2*time.Second, time.Millisecond)
	state.Lock()
	clock := state.timeSource
	state.timeSource = fixedGBTClock{clock, clock.AdjustedTime().Add(-24 * time.Hour)}
	state.Unlock()
	extendExpiryBranch(t, s, 9)
	<-done
	requireQueryCode(t, pollErr, btcjson.ErrRPCOutOfRange)
	require.Nil(t, result)

	for _, old := range []string{"", "old-format", id} {
		got, err := request(old)
		requireQueryCode(t, err, btcjson.ErrRPCOutOfRange)
		require.Nil(t, got)
	}
	state.Lock()
	state.timeSource = clock
	remaining := len(state.notifyMap)
	state.Unlock()
	require.Zero(t, remaining)
	got, err := request(id)
	require.NoError(t, err)
	recovered := got.(*btcjson.GetBlockTemplateResult)
	require.NotEqual(t, id, recovered.LongPollID)
	require.Equal(t, s.cfg.Chain.BestSnapshot().Hash.String(), recovered.PreviousHash)
	require.LessOrEqual(t, recovered.CurTime, recovered.MaxTime)
	require.NotNil(t, recovered.SubmitOld)
	require.False(t, *recovered.SubmitOld)
}
