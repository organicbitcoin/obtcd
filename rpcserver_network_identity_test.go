// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/mining/cpuminer"
	"github.com/stretchr/testify/require"
)

type offlineInfoPeers struct{ rpcserverConnManager }

func (offlineInfoPeers) ConnectedCount() int32 { return 0 }

func TestRPCNetworkIdentity(t *testing.T) {
	s := newPreviewRPC(t, 0, 0)
	s.cfg.ConnMgr = offlineInfoPeers{}
	s.cfg.CPUMiner = &cpuminer.CPUMiner{}
	s.cfg.TxMemPool = &mempool.TxPool{}
	saved := cfg
	t.Cleanup(func() { cfg = saved })
	for _, tc := range []struct {
		params  *chaincfg.Params
		testnet bool
	}{
		{&chaincfg.ObtcTestNetParams, true},
		{&chaincfg.ObtcMainNetParams, false},
		{&chaincfg.ObtcMainNet72hParams, false},
		{&chaincfg.ObtcRegTestParams, false},
		{&chaincfg.TestNet3Params, true},
		{&chaincfg.TestNet4Params, true},
		{&chaincfg.MainNetParams, false},
		{&chaincfg.RegressionNetParams, false},
		{&chaincfg.SimNetParams, false},
		{&chaincfg.SigNetParams, false},
	} {
		t.Run(tc.params.Name, func(t *testing.T) {
			// The RPC server is bound to the selected network parameters.
			// Config flags need not be populated for an embedded server.
			cfg = &config{}
			s.cfg.ChainParams = tc.params
			info, err := handleGetInfo(s, nil, nil)
			require.NoError(t, err)
			mining, err := handleGetMiningInfo(s, nil, nil)
			require.NoError(t, err)
			require.Equal(t, tc.testnet, info.(*btcjson.InfoChainResult).TestNet)
			require.Equal(t, tc.testnet, mining.(*btcjson.GetMiningInfoResult).TestNet)
		})
	}
}
