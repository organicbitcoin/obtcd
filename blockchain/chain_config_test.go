// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestNewChainConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Config)
	}{
		{"nil database", func(c *Config) { c.DB = nil }},
		{"nil params", func(c *Config) { c.ChainParams = nil }},
		{"nil time source", func(c *Config) { c.TimeSource = nil }},
		{"nil genesis", func(c *Config) { c.ChainParams.GenesisBlock = nil }},
		{"nil genesis hash", func(c *Config) { c.ChainParams.GenesisHash = nil }},
		{"wrong genesis hash", func(c *Config) { c.ChainParams.GenesisHash = &chainhash.Hash{88} }},
		{"nil work limit", func(c *Config) { c.ChainParams.PowLimit = nil }},
		{"zero work limit", func(c *Config) { c.ChainParams.PowLimit = new(big.Int) }},
		{"subsecond block", func(c *Config) { c.ChainParams.TargetTimePerBlock = time.Millisecond }},
		{"negative block interval", func(c *Config) { c.ChainParams.TargetTimePerBlock = -time.Second }},
		{"empty retarget", func(c *Config) { c.ChainParams.TargetTimespan = time.Second }},
		{"excessive retarget blocks", func(c *Config) {
			c.ChainParams.TargetTimePerBlock = time.Second
			c.ChainParams.TargetTimespan = (math.MaxInt32 + 1) * time.Second
		}},
		{"zero factor", func(c *Config) { c.ChainParams.RetargetAdjustmentFactor = 0 }},
		{"negative factor", func(c *Config) { c.ChainParams.RetargetAdjustmentFactor = -2 }},
		{"overflow timespan", func(c *Config) { c.ChainParams.RetargetAdjustmentFactor = math.MaxInt64 }},
		{"empty activation window", func(c *Config) { c.ChainParams.MinerConfirmationWindow = 0 }},
		{"excessive activation window", func(c *Config) { c.ChainParams.MinerConfirmationWindow = math.MaxInt32 + 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := chaincfg.RegressionNetParams
			db := deploymentTestDB(t, &params)
			cfg := &Config{DB: db, ChainParams: &params, TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20}
			tc.change(cfg)
			invalid, err := New(cfg)
			var assertion AssertError
			require.ErrorAs(t, err, &assertion)
			require.Nil(t, invalid)
			require.NoError(t, db.View(func(tx database.Tx) error {
				require.False(t, HasChainState(tx))
				return nil
			}))
			// A configuration fix can be retried with the same database.
			healthy := chaincfg.RegressionNetParams
			chain, err := New(&Config{DB: db, ChainParams: &healthy, TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
			require.NoError(t, err)
			require.Equal(t, *healthy.GenesisHash, chain.BestSnapshot().Hash)
		})
	}
	t.Run("nil config", func(t *testing.T) {
		chain, err := New(nil)
		var assertion AssertError
		require.ErrorAs(t, err, &assertion)
		require.Nil(t, chain)
	})
}

func TestNewChainBuiltInNetworks(t *testing.T) {
	for _, p := range []*chaincfg.Params{
		&chaincfg.MainNetParams, &chaincfg.TestNet3Params, &chaincfg.TestNet4Params, &chaincfg.RegressionNetParams,
		&chaincfg.SimNetParams, &chaincfg.SigNetParams, &chaincfg.ObtcMainNetParams, &chaincfg.ObtcMainNet72hParams,
		&chaincfg.ObtcTestNetParams, &chaincfg.ObtcRegTestParams,
	} {
		t.Run(p.Name, func(t *testing.T) {
			cfg := &Config{DB: deploymentTestDB(t, p), ChainParams: p, Checkpoints: p.Checkpoints,
				TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20}
			for range 2 {
				chain, err := New(cfg)
				require.NoError(t, err)
				require.Equal(t, *p.GenesisHash, chain.BestSnapshot().Hash)
				require.EqualValues(t, p.TargetTimespan/p.TargetTimePerBlock, chain.blocksPerRetarget)
				require.Zero(t, chain.BestSnapshot().Height)
			}
		})
	}
}
