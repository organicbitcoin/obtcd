// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"flag"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

func TestRehearsalBounds(t *testing.T) {
	_, err := parseConfig([]string{"--help"})
	require.ErrorIs(t, err, flag.ErrHelp)
	for _, args := range [][]string{
		{}, {"--dbpath=x"}, {"--dbpath=x", "--fork-height=0", "--fork-hash= "},
	} {
		_, err := parseConfig(args)
		require.Error(t, err)
	}
	args := []string{"--network=obtcmainnet", "--dbpath=x", "--fork-height=0", "--fork-hash=" + chaincfg.RegressionNetParams.GenesisHash.String()}
	for _, bad := range []string{"extra", "--blocks=0", "--blocks=-3", "--fork-height=-2", "--network=unknown", "--fork-height=2147483647", "--fork-height=4294967296", "--blocks=2147483648", "--btc-next-bits=4294967296"} {
		t.Run(bad, func(t *testing.T) { _, err := parseConfig(append(args, bad)); require.Error(t, err) })
	}
	maxAnchor := math.MaxInt32 - 2016
	args = append(args, fmt.Sprintf("--fork-height=%d", maxAnchor))
	_, err = parseConfig(append(args, "--blocks=2016"))
	require.NoError(t, err)
	_, err = parseConfig(append(args, "--blocks=2017"))
	require.Error(t, err)
	for _, height := range []int32{-1, math.MaxInt32 - 2015, math.MaxInt32} {
		_, err := rehearsalParams("obtcmainnet", height)
		require.Error(t, err)
	}
	if strconv.IntSize > 32 {
		cfg := forkFixture(t)
		wrapped := int64(1) << 32
		cfg.ForkHeight = int(wrapped)
		_, err := run(cfg)
		require.Error(t, err)
	}
}

func TestRehearsalDBHeaderRules(t *testing.T) {
	cfg := forkFixture(t)
	genesis := chaincfg.RegressionNetParams.GenesisBlock.Header
	for _, length := range []int{1, 2, 2015, 2016, 2017, 2050} {
		t.Run(fmt.Sprintf("%d", length), func(t *testing.T) {
			local := *cfg
			local.Blocks = length
			report, err := run(&local)
			require.NoError(t, err)
			require.Equal(t, local.ForkHash, report.ForkHash)
			require.Equal(t, genesis.Bits, report.AnchorBits)
			require.True(t, genesis.Timestamp.Equal(report.AnchorTime))
			require.EqualValues(t, 1, report.FirstOBTCHeight)
			require.EqualValues(t, 0x1d00ffff, report.FirstOBTCBits)
			require.Equal(t, genesis.Bits, report.BTCNextBitsChecked)
			require.True(t, report.BTCNextRejected)
			require.Contains(t, report.BTCNextRejectError, "difficulty")
			require.Equal(t, length, report.SimulatedBlocks)
			require.EqualValues(t, length, report.SimulationTipHeight)
			require.EqualValues(t, 0x1d00ffff, report.SimulationTipBits)
			require.EqualValues(t, 2016, report.ForkDAABootstrapEnd)
			require.Equal(t, time.Hour.String(), report.ForkDAABootstrapHalfLife)
			require.Equal(t, (48 * time.Hour).String(), report.ForkDAANormalHalfLife)
		})
	}
	cfg.BTCNextBits = 0x1c123456
	report, err := run(cfg)
	require.NoError(t, err)
	require.EqualValues(t, cfg.BTCNextBits, report.BTCNextBitsChecked)
	cfg.BTCNextBits = 0x1d00ffff
	_, err = run(cfg)
	require.Error(t, err)
	for name, change := range map[string]func(*config){
		"wrong hash":       func(c *config) { c.ForkHash = strings.Repeat("0", 64) },
		"bad hash":         func(c *config) { c.ForkHash = "g" },
		"missing height":   func(c *config) { c.ForkHeight = 1 },
		"other network":    func(c *config) { c.Network = "other" },
		"wrong 72h height": func(c *config) { c.Network = "obtcmainnet72h" },
		"unknown dbnet":    func(c *config) { c.DBNet = "other" },
		"missing driver":   func(c *config) { c.DBType = "no-driver" },
	} {
		t.Run(name, func(t *testing.T) {
			local := *cfg
			local.BTCNextBits = 0
			change(&local)
			_, err := run(&local)
			require.Error(t, err)
		})
	}
}

func TestSimulationHeaderLimits(t *testing.T) {
	p, err := rehearsalParams("obtcmainnet", 0)
	require.NoError(t, err)
	cfg := &config{Blocks: 2}
	hdr := chaincfg.RegressionNetParams.GenesisBlock.Header
	hdr.Timestamp = time.Unix(math.MaxUint32-1200, 0)
	r, err := simulate(cfg, p, &hdr)
	require.NoError(t, err)
	require.EqualValues(t, 2, r.SimulationTipHeight)
	hdr.Timestamp = hdr.Timestamp.Add(time.Second)
	_, err = simulate(cfg, p, &hdr)
	require.ErrorContains(t, err, "timestamp")
	hdr.Timestamp = time.Unix(-1, 0)
	_, err = simulate(cfg, p, &hdr)
	require.ErrorContains(t, err, "timestamp")
	hdr = chaincfg.RegressionNetParams.GenesisBlock.Header
	invalid := *p
	invalid.ForkDAAStartHeight = 3
	_, err = simulate(cfg, &invalid, &hdr)
	require.ErrorContains(t, err, "fork reset")
	invalid = *p
	invalid.ForkDAABootstrapHalfLife = 0
	_, err = simulate(cfg, &invalid, &hdr)
	require.ErrorContains(t, err, "calculate difficulty")
	// Vary both the simulated anchor and phase transition without using
	// an operator's database. Crossing the 72h boundary uses H+24.
	cfg.ForkHeight = int(chaincfg.ObtcMainNet72hForkHeight)
	cfg.Network = "obtcmainnet72h"
	p, err = cfg.params()
	require.NoError(t, err)
	for _, length := range []int{1, 23, 24, 25, 48} {
		cfg.Blocks = length
		report, err := simulate(cfg, p, &hdr)
		require.NoError(t, err)
		require.Equal(t, chaincfg.ObtcMainNet72hActivationHeight, report.ForkDAABootstrapEnd)
		require.Equal(t, chaincfg.ObtcMainNet72hForkHeight+int32(length), report.SimulationTipHeight)
		require.Equal(t, p.ForkDAAForkResetBits, report.SimulationTipBits)
	}
}

func TestSimulationHistory(t *testing.T) {
	n := &rehearsalNode{height: 42, spacing: 600, timestamp: 10000, bits: []uint32{11, 22, 33}}
	require.EqualValues(t, 33, n.Bits())
	require.Same(t, n, n.RelativeAncestorCtx(0))
	require.Nil(t, n.RelativeAncestorCtx(-1))
	require.Nil(t, n.RelativeAncestorCtx(3))
	require.EqualValues(t, 22, n.Parent().Bits())
	start := n.RelativeAncestorCtx(2)
	require.EqualValues(t, 11, start.Bits())
	require.EqualValues(t, 40, start.Height())
	require.EqualValues(t, 8800, start.Timestamp())
	require.Nil(t, start.Parent())
	require.Nil(t, (*rehearsalNode)(nil).Parent())
	p, err := rehearsalParams("obtcmainnet", 10)
	require.NoError(t, err)
	c := rehearsalChain{params: p}
	require.EqualValues(t, 2016, c.BlocksPerRetarget())
	require.Equal(t, int64(p.TargetTimespan/time.Second)/p.RetargetAdjustmentFactor, c.MinRetargetTimespan())
	require.Equal(t, int64(p.TargetTimespan/time.Second)*p.RetargetAdjustmentFactor, c.MaxRetargetTimespan())
	require.True(t, c.VerifyCheckpoint(0, nil))
	checkpoint, err := c.FindPreviousCheckpoint()
	require.NoError(t, err)
	require.Nil(t, checkpoint)
	p.PowLimit.SetInt64(1)
	require.NotEqual(t, 0, p.PowLimit.Cmp(chaincfg.ObtcMainNetParams.PowLimit))
}
