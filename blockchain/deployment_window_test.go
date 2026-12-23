// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

const windowDeployment = chaincfg.DeploymentTestDummy
const testSignal int32 = 1 << 7

// Keep all other deployments active so the expected signal is unambiguous.
// Window heights 0..3, 4..7, 8..11 and 12..15 include genesis.
func windowTestParams() chaincfg.Params {
	params := chaincfg.ObtcRegTestParams
	params.MinerConfirmationWindow = 4
	params.RuleChangeActivationThreshold = 3
	for i := range params.Deployments {
		params.Deployments[i].AlwaysActiveHeight = 1
	}
	params.Deployments[windowDeployment] = chaincfg.ConsensusDeployment{
		BitNumber:         7,
		DeploymentStarter: chaincfg.NewMedianTimeDeploymentStarter(time.Time{}),
		DeploymentEnder:   chaincfg.NewMedianTimeDeploymentEnder(time.Time{}),
	}
	return params
}

func extendVersionChain(b *BlockChain, version int32) *blockNode {
	parent := b.bestChain.Tip()
	node := newFakeNode(parent, version, b.chainParams.PowLimitBits, time.Unix(parent.timestamp+1, 0))
	b.index.AddNode(node)
	b.bestChain.SetTip(node)
	return node
}

func checkWindowState(t *testing.T, b *BlockChain, want ThresholdState) {
	t.Helper()
	state, err := b.ThresholdState(windowDeployment)
	require.NoError(t, err)
	require.Equal(t, want, state, "at height %d", b.bestChain.Height())
	info, err := b.ChainInfo()
	require.NoError(t, err)
	require.Equal(t, want, info.Deployments[windowDeployment])
	tip := b.bestChain.Tip()
	require.Equal(t, tip.workSum, info.WorkSum)
	require.NotSame(t, tip.workSum, info.WorkSum)
	active, err := b.IsDeploymentActive(windowDeployment)
	require.NoError(t, err)
	require.Equal(t, want == ThresholdActive, active)
	version, err := b.CalcNextBlockVersion()
	require.NoError(t, err)
	expected := int32(vbTopBits)
	if want == ThresholdStarted || want == ThresholdLockedIn {
		expected |= testSignal
	}
	require.Equal(t, expected, version)
}

type windowCondition struct {
	startErr, endErr error
	ended            bool
}

func (c *windowCondition) HasStarted(*wire.BlockHeader) (bool, error) {
	return c.startErr == nil, c.startErr
}
func (c *windowCondition) HasEnded(*wire.BlockHeader) (bool, error) {
	return c.ended, c.endErr
}

// Clock failures are local. Never cache an inactive or expired state as
// though evaluation had succeeded.
func TestDeploymentWindowRetry(t *testing.T) {
	for _, tc := range []struct {
		name          string
		start, speedy bool
		height        int32
		want          ThresholdState
	}{
		{"start lookup", true, false, 3, ThresholdStarted},
		{"expiry before start", false, false, 3, ThresholdFailed},
		{"expiry during voting", false, false, 7, ThresholdFailed},
		{"speedy expiry after voting", false, true, 7, ThresholdFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := windowTestParams()
			condition := &windowCondition{}
			deployment := &params.Deployments[windowDeployment]
			deployment.DeploymentStarter = condition
			deployment.DeploymentEnder = condition
			if tc.speedy {
				deployment.CustomActivationThreshold = 2
			}
			chain := newFakeChain(&params)
			for chain.bestChain.Height() < tc.height {
				extendVersionChain(chain, vbTopBits)
				if chain.bestChain.Height() == 3 && tc.height > 3 {
					checkWindowState(t, chain, ThresholdStarted)
				}
			}
			failure := errors.New("deployment clock unavailable")
			if tc.start {
				condition.startErr = failure
			} else {
				condition.endErr = failure
			}
			_, err := chain.ThresholdState(windowDeployment)
			require.ErrorIs(t, err, failure)
			info, err := chain.ChainInfo()
			require.ErrorIs(t, err, failure)
			require.Nil(t, info)
			active, err := chain.IsDeploymentActive(windowDeployment)
			require.ErrorIs(t, err, failure)
			require.False(t, active)
			version, err := chain.CalcNextBlockVersion()
			require.ErrorIs(t, err, failure)
			require.Zero(t, version)
			_, cache := chain.deploymentForNextBlock(chain.bestChain.Tip(), windowDeployment)
			_, found := cache.Lookup(&chain.bestChain.Tip().hash)
			require.False(t, found)
			condition.startErr, condition.endErr = nil, nil
			condition.ended = !tc.start
			checkWindowState(t, chain, tc.want)
			condition.startErr, condition.endErr = failure, failure
			checkWindowState(t, chain, tc.want)
		})
	}
}

func TestDeploymentWindowGenesisClock(t *testing.T) {
	params := windowTestParams()
	params.MinerConfirmationWindow = 1
	params.RuleChangeActivationThreshold = 1
	genesis := params.GenesisBlock.Header
	params.Deployments[windowDeployment].DeploymentStarter = chaincfg.NewMedianTimeDeploymentStarter(genesis.Timestamp)
	chain := newFakeChain(&params)
	got, err := chain.PastMedianTime(&genesis)
	require.NoError(t, err)
	require.True(t, genesis.Timestamp.Equal(got))
	checkWindowState(t, chain, ThresholdStarted)
	extendVersionChain(chain, vbTopBits|testSignal)
	checkWindowState(t, chain, ThresholdLockedIn)
	extendVersionChain(chain, vbTopBits)
	checkWindowState(t, chain, ThresholdActive)
	_, err = chain.PastMedianTime(nil)
	require.Error(t, err)
	other := genesis
	other.Nonce++
	_, err = chain.PastMedianTime(&other)
	require.Error(t, err)
}

// Two forks reach the same window heights with different votes. After
// switching back and forth, cached and cold answers must still agree.
func TestDeploymentWindowBranches(t *testing.T) {
	params := windowTestParams()
	chain := newFakeChain(&params)
	checkWindowState(t, chain, ThresholdDefined)
	for i := 1; i < 3; i++ {
		extendVersionChain(chain, vbTopBits|testSignal)
		checkWindowState(t, chain, ThresholdDefined)
	}
	fork := extendVersionChain(chain, vbTopBits)
	checkWindowState(t, chain, ThresholdStarted)
	const vote = vbTopBits | testSignal
	for _, v := range []int32{vote, vbTopBits, vote, vote} {
		extendVersionChain(chain, v)
	}
	locked := chain.bestChain.Tip()
	checkWindowState(t, chain, ThresholdLockedIn)
	for i := 0; i < 4; i++ {
		extendVersionChain(chain, vbTopBits)
	}
	active := chain.bestChain.Tip()
	checkWindowState(t, chain, ThresholdActive)

	chain.bestChain.SetTip(fork)
	// Legacy versions carrying the same low bit do not count as votes.
	for _, v := range []int32{vote, testSignal, vote, vbTopBits} {
		extendVersionChain(chain, v)
	}
	minority := chain.bestChain.Tip()
	checkWindowState(t, chain, ThresholdStarted)
	for i := 0; i < 4; i++ {
		extendVersionChain(chain, vote)
	}
	lateLock := chain.bestChain.Tip()
	checkWindowState(t, chain, ThresholdLockedIn)
	for _, tc := range []struct {
		tip  *blockNode
		want ThresholdState
	}{
		{active, ThresholdActive}, {lateLock, ThresholdLockedIn},
		{minority, ThresholdStarted}, {locked, ThresholdLockedIn},
		{fork, ThresholdStarted}, {active, ThresholdActive},
	} {
		chain.bestChain.SetTip(tc.tip)
		checkWindowState(t, chain, tc.want)
		chain.deploymentCaches = newThresholdCaches(chaincfg.DefinedDeployments)
		checkWindowState(t, chain, tc.want)
	}
	for _, id := range []uint32{chaincfg.DefinedDeployments, ^uint32(0)} {
		_, err := chain.ThresholdState(id)
		require.ErrorIs(t, err, DeploymentError(id))
		active, err := chain.IsDeploymentActive(id)
		require.False(t, active)
		require.ErrorIs(t, err, DeploymentError(id))
	}
}

func TestDeploymentWindowActivationBounds(t *testing.T) {
	params := windowTestParams()
	d := &params.Deployments[windowDeployment]
	d.CustomActivationThreshold = 2
	d.MinActivationHeight = 16
	clock := &windowCondition{}
	d.DeploymentStarter = clock
	d.DeploymentEnder = clock
	chain := newFakeChain(&params)
	// An expiration lookup is unnecessary if the custom vote passes.
	clock.endErr = errors.New("unused expiry lookup")
	for height := int32(1); height <= 19; height++ {
		version := int32(vbTopBits)
		if height == 4 || height == 6 {
			version |= testSignal
		}
		extendVersionChain(chain, version)
		var want ThresholdState
		switch {
		case height < 3:
			want = ThresholdDefined
		case height < 7:
			want = ThresholdStarted
		case height < 15:
			want = ThresholdLockedIn
		default:
			want = ThresholdActive
		}
		checkWindowState(t, chain, want)
	}

	// An always-active height need not coincide with a window boundary.
	d.AlwaysActiveHeight = 6
	chain = newFakeChain(&params)
	for i := 0; i < 4; i++ {
		extendVersionChain(chain, vbTopBits)
	}
	checkWindowState(t, chain, ThresholdStarted)
	tip := extendVersionChain(chain, vbTopBits)
	checkWindowState(t, chain, ThresholdActive)
	chain.bestChain.SetTip(tip.parent)
	checkWindowState(t, chain, ThresholdStarted)
}

func TestUnknownVersionSignals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int32
		warn    bool
	}{
		{"expected signal", vbTopBits | testSignal, false},
		{"unknown signal", vbTopBits | 1<<19, true},
		{"legacy version", 1 << 19, false},
		{"no signal", vbTopBits, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := windowTestParams()
			chain := newFakeChain(&params)
			for height := 1; height <= 13; height++ {
				version := int32(vbTopBits)
				if height >= 4 && height < 8 {
					version = tc.version
				}
				tip := extendVersionChain(chain, version)
				require.NoError(t, chain.warnUnknownRuleActivations(tip))
				require.Equal(t, tc.warn && height >= 12, chain.unknownRulesWarned, "at %d", height)
			}
		})
	}
}

// A temporary clock failure during cache warmup must not change the
// stored chain. Reopen and retry with the same database and conditions.
func TestDeploymentWindowRestart(t *testing.T) {
	params := windowTestParams()
	clock := &windowCondition{}
	params.Deployments[windowDeployment].DeploymentStarter = clock
	cfg := &Config{DB: deploymentTestDB(t, &params), ChainParams: &params, TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20}
	chain, err := New(cfg)
	require.NoError(t, err)
	tip, err := chain.BlockByHeight(0)
	require.NoError(t, err)
	for i := 0; i < 8; i++ {
		tip, _, err = addBlock(chain, tip, nil)
		require.NoError(t, err)
	}
	checkWindowState(t, chain, ThresholdStarted)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	clock.startErr = errors.New("cannot read deployment time")
	failed, err := New(cfg)
	require.ErrorIs(t, err, clock.startErr)
	require.Nil(t, failed)
	clock.startErr = nil
	reopened, err := New(cfg)
	require.NoError(t, err)
	require.Equal(t, *tip.Hash(), reopened.BestSnapshot().Hash)
	checkWindowState(t, reopened, ThresholdStarted)
}

func TestDeploymentWindowMissingCondition(t *testing.T) {
	for _, start := range []bool{false, true} {
		params := windowTestParams()
		d := &params.Deployments[windowDeployment]
		if start {
			d.DeploymentStarter = nil
		} else {
			d.DeploymentEnder = nil
		}
		chain := newFakeChain(&params)
		for i := 0; i < 3; i++ {
			extendVersionChain(chain, vbTopBits)
		}
		_, err := chain.CalcNextBlockVersion()
		var configErr AssertError
		require.ErrorAs(t, err, &configErr)
	}
}
