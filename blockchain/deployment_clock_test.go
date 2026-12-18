// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func deploymentTestDB(t *testing.T, params *chaincfg.Params) database.DB {
	t.Helper()
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "blocks"), params.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

// Each chain has its own block index. A header following a block in one
// index cannot be evaluated against the clock of the other chain.
func TestDeploymentClockIsolation(t *testing.T) {
	params := chaincfg.ObtcRegTestParams
	when := params.GenesisBlock.Header.Timestamp
	start := chaincfg.NewMedianTimeDeploymentStarter(when.Add(time.Second))
	end := chaincfg.NewMedianTimeDeploymentEnder(when.Add(2 * time.Second))
	const id = chaincfg.DeploymentCSV
	params.Deployments[id].DeploymentStarter = start
	params.Deployments[id].DeploymentEnder = end
	open := func() *BlockChain {
		db := deploymentTestDB(t, &params)
		chain, err := New(&Config{DB: db, ChainParams: &params, TimeSource: NewMedianTime()})
		require.NoError(t, err)
		return chain
	}
	first := open()
	parent := newFakeNode(first.bestChain.Tip(), 1, params.PowLimitBits, when.Add(time.Second))
	first.index.AddNode(parent)
	header := newFakeNode(parent, 1, params.PowLimitBits, when.Add(2*time.Second)).Header()
	checker, _ := first.deploymentForNextBlock(parent, id)
	check := func() {
		t.Helper()
		started, err := checker.deployment.DeploymentStarter.HasStarted(&header)
		require.NoError(t, err)
		require.True(t, started)
		ended, err := checker.deployment.DeploymentEnder.HasEnded(&header)
		require.NoError(t, err)
		require.False(t, ended)
	}
	check()
	second := open()
	check()
	other, _ := second.deploymentForNextBlock(parent, id)
	_, err := other.deployment.DeploymentStarter.HasStarted(&header)
	require.Error(t, err)
	require.NotSame(t, checker.deployment.DeploymentStarter, other.deployment.DeploymentStarter)
	require.NotSame(t, checker.deployment.DeploymentEnder, other.deployment.DeploymentEnder)
	_, err = start.HasStarted(&header)
	require.ErrorIs(t, err, chaincfg.ErrNoBlockClock)
	_, err = end.HasEnded(&header)
	require.ErrorIs(t, err, chaincfg.ErrNoBlockClock)
}

func TestDeploymentClockNetworks(t *testing.T) {
	for _, params := range []*chaincfg.Params{&chaincfg.MainNetParams, &chaincfg.ObtcMainNetParams,
		&chaincfg.ObtcMainNet72hParams, &chaincfg.ObtcTestNetParams, &chaincfg.ObtcRegTestParams} {
		t.Run(params.Name, func(t *testing.T) {
			a, b := newFakeChain(params), newFakeChain(params)
			for _, height := range []int32{0, chaincfg.ObtcMainNetForkHeight - 1, chaincfg.ObtcMainNetForkHeight} {
				prev := &blockNode{height: height}
				p := chaincfg.ConsensusParamsAtHeight(params, height+1)
				for id, d := range p.Deployments {
					l, lc := a.deploymentForNextBlock(prev, uint32(id))
					r, rc := b.deploymentForNextBlock(prev, uint32(id))
					require.Same(t, p, l.params)
					require.NotSame(t, lc, rc)
					if start, ok := d.DeploymentStarter.(*chaincfg.MedianTimeDeploymentStarter); ok {
						actual := l.deployment.DeploymentStarter.(*chaincfg.MedianTimeDeploymentStarter)
						require.NotSame(t, start, actual)
						require.NotSame(t, actual, r.deployment.DeploymentStarter)
						require.Equal(t, start.StartTime(), actual.StartTime())
					}
					if end, ok := d.DeploymentEnder.(*chaincfg.MedianTimeDeploymentEnder); ok {
						actual := l.deployment.DeploymentEnder.(*chaincfg.MedianTimeDeploymentEnder)
						require.NotSame(t, end, actual)
						require.NotSame(t, actual, r.deployment.DeploymentEnder)
						require.Equal(t, end.EndTime(), actual.EndTime())
					}
					want := d
					want.DeploymentStarter = l.deployment.DeploymentStarter
					want.DeploymentEnder = l.deployment.DeploymentEnder
					require.Equal(t, want, *l.deployment)
				}
			}
		})
	}
}

func TestDeploymentClockConcurrentNew(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	const count = 4
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range count {
		db := deploymentTestDB(t, params)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			chain, err := New(&Config{DB: db, ChainParams: params, TimeSource: NewMedianTime()})
			if err != nil {
				t.Errorf("open chain: %v", err)
				return
			}
			checker, _ := chain.deploymentForNextBlock(nil, chaincfg.DeploymentCSV)
			header := wire.BlockHeader{PrevBlock: *params.GenesisHash, Timestamp: params.GenesisBlock.Header.Timestamp.Add(time.Second)}
			if _, err := checker.deployment.DeploymentStarter.HasStarted(&header); err != nil {
				t.Errorf("read deployment clock: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
}

type callerTimeCondition struct {
	clock chaincfg.BlockClock
}

func (c *callerTimeCondition) SynchronizeClock(clock chaincfg.BlockClock) { c.clock = clock }
func (c *callerTimeCondition) HasStarted(*wire.BlockHeader) (bool, error) { return true, nil }
func (c *callerTimeCondition) HasEnded(*wire.BlockHeader) (bool, error)   { return false, nil }

func TestDeploymentClockCustom(t *testing.T) {
	params := chaincfg.ObtcRegTestParams
	starter, ender := &callerTimeCondition{}, &callerTimeCondition{}
	params.Deployments[chaincfg.DeploymentCSV].DeploymentStarter = starter
	params.Deployments[chaincfg.DeploymentCSV].DeploymentEnder = ender
	chain := newFakeChain(&params)
	d, _ := chain.deploymentForNextBlock(nil, chaincfg.DeploymentCSV)
	require.Same(t, starter, d.deployment.DeploymentStarter)
	require.Same(t, ender, d.deployment.DeploymentEnder)
	require.Same(t, chain, starter.clock)
	require.Same(t, chain, ender.clock)
}

func TestDeploymentClockFailedSetup(t *testing.T) {
	params := chaincfg.ObtcRegTestParams
	starter := chaincfg.NewMedianTimeDeploymentStarter(time.Time{})
	ender := chaincfg.NewMedianTimeDeploymentEnder(time.Time{})
	params.Deployments[chaincfg.DeploymentCSV].DeploymentStarter = starter
	params.Deployments[chaincfg.DeploymentCSV].DeploymentEnder = ender
	db := deploymentTestDB(t, &params)
	failure := errors.New("setup interrupted")
	cfg := &Config{DB: db, ChainParams: &params, TimeSource: NewMedianTime(),
		IndexManagerSetup: func(*BlockChain) error { return failure }}
	failed, err := New(cfg)
	require.ErrorIs(t, err, failure)
	require.Nil(t, failed)
	_, err = starter.HasStarted(nil)
	require.ErrorIs(t, err, chaincfg.ErrNoBlockClock)
	_, err = ender.HasEnded(nil)
	require.ErrorIs(t, err, chaincfg.ErrNoBlockClock)

	cfg.IndexManagerSetup = nil
	chain, err := New(cfg)
	require.NoError(t, err)
	d, _ := chain.deploymentForNextBlock(nil, chaincfg.DeploymentCSV)
	started, err := d.deployment.DeploymentStarter.HasStarted(nil)
	require.NoError(t, err)
	require.True(t, started)
	ended, err := d.deployment.DeploymentEnder.HasEnded(nil)
	require.NoError(t, err)
	require.False(t, ended)
}
