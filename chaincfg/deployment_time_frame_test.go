// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package chaincfg

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type deploymentClockProbe struct {
	seen *wire.BlockHeader
	now  time.Time
	err  error
}

func (p *deploymentClockProbe) PastMedianTime(h *wire.BlockHeader) (time.Time, error) {
	p.seen = h
	return p.now, p.err
}

func TestDeploymentMedianTime(t *testing.T) {
	instant := time.Unix(1700000000, 0).UTC()
	header := &wire.BlockHeader{Timestamp: instant.Add(24 * time.Hour)}
	fail := errors.New("no parent")
	for _, test := range []struct {
		name    string
		when    time.Time
		failure error
		want    bool
	}{
		{"before", instant.Add(-time.Second), nil, false},
		{"equal", instant, nil, true},
		{"after", instant.Add(time.Second), nil, true},
		{"equal in different zone", instant.In(time.FixedZone("test", -5*60*60)), nil, true},
		{"clock error", instant.Add(time.Second), fail, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			start, end := NewMedianTimeDeploymentStarter(instant), NewMedianTimeDeploymentEnder(instant)
			require.Equal(t, instant, start.StartTime())
			require.Equal(t, instant, end.EndTime())
			for _, op := range []struct {
				bind func(BlockClock)
				read func(*wire.BlockHeader) (bool, error)
			}{{start.SynchronizeClock, start.HasStarted}, {end.SynchronizeClock, end.HasEnded}} {
				got, err := op.read(header)
				require.ErrorIs(t, err, ErrNoBlockClock)
				require.False(t, got)
				p := &deploymentClockProbe{now: test.when, err: test.failure}
				op.bind(p)
				got, err = op.read(header)
				require.ErrorIs(t, err, test.failure)
				require.Equal(t, test.want, got)
				require.Same(t, header, p.seen)
				op.bind(nil)
				_, err = op.read(header)
				require.ErrorIs(t, err, ErrNoBlockClock)
			}
		})
	}
}

func TestDeploymentOpenWindow(t *testing.T) {
	// A zero time is distinct from the Unix epoch. An open window still
	// requires clock synchronization but never consults the supplied clock.
	p := &deploymentClockProbe{err: errors.New("clock should not be read")}
	start := NewMedianTimeDeploymentStarter(time.Time{})
	end := NewMedianTimeDeploymentEnder(time.Time{})
	_, err := start.HasStarted(nil)
	require.ErrorIs(t, err, ErrNoBlockClock)
	_, err = end.HasEnded(nil)
	require.ErrorIs(t, err, ErrNoBlockClock)
	start.SynchronizeClock(p)
	end.SynchronizeClock(p)
	header := &wire.BlockHeader{}
	got, err := start.HasStarted(header)
	require.NoError(t, err)
	require.True(t, got)
	got, err = end.HasEnded(header)
	require.NoError(t, err)
	require.False(t, got)
	require.Nil(t, p.seen)
	epoch := NewMedianTimeDeploymentEnder(time.Unix(0, 0))
	epoch.SynchronizeClock(p)
	_, err = epoch.HasEnded(header)
	require.ErrorIs(t, err, p.err)
	require.Same(t, header, p.seen)
}

func TestDeploymentEffectiveHeight(t *testing.T) {
	for _, test := range []struct{ configured, want uint32 }{
		{0, math.MaxUint32}, {1, 1}, {math.MaxInt32, math.MaxInt32},
		{math.MaxInt32 + 1, math.MaxInt32 + 1}, {math.MaxUint32, math.MaxUint32},
	} {
		d := ConsensusDeployment{AlwaysActiveHeight: test.configured}
		require.Equal(t, test.want, d.EffectiveAlwaysActiveHeight())
		require.Equal(t, test.configured, d.AlwaysActiveHeight)
	}
}

func TestOBTCCandidateRules(t *testing.T) {
	for _, net := range []*Params{&MainNetParams, &ObtcMainNetParams, &ObtcMainNet72hParams, &ObtcTestNetParams, &ObtcRegTestParams} {
		t.Run(net.Name, func(t *testing.T) {
			// Use a caller copy so network identity cannot depend on pointer equality.
			configured := *net
			anchor := GetOBTCForkHeight(net)
			for _, height := range []int32{0, anchor - 1, anchor, anchor + 1, ObtcMainNetForkHeight, ObtcMainNetFirstBlockHeight, math.MaxInt32} {
				expected := &configured
				if net == &ObtcMainNetParams && height <= ObtcMainNetForkHeight {
					expected = &MainNetParams
				}
				require.Same(t, expected, ConsensusParamsAtHeight(&configured, height), "height %d", height)
				require.Equal(t, net.Net, configured.Net)
				require.Equal(t, GetExpiryParams(net), GetExpiryParams(&configured))
			}
			if ep := GetExpiryParams(&configured); ep != nil {
				require.Equal(t, ep.WindowBlocks, ep.CalculateExpiryKey(0))
				require.Equal(t, uint64(math.MaxInt32)+ep.WindowBlocks, ep.CalculateExpiryKey(math.MaxInt32))
				// Changing a local forecast must not update a network default.
				ep.WindowBlocks++
				require.NotEqual(t, ep.WindowBlocks, GetExpiryParams(&configured).WindowBlocks)
			}
		})
	}
}
