// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// Change only the private index tip. The generic index manager and chain
// records stay coherent, as they would be after damage to a single key.
func changeExpiryTip(t *testing.T, s *rpcServer, key string, value []byte) func() {
	t.Helper()
	var old []byte
	put := func(v []byte) error {
		return s.cfg.DB.Update(func(tx database.Tx) error {
			meta := tx.Metadata().Bucket([]byte("expiry-meta"))
			if old == nil {
				old = append([]byte(nil), meta.Get([]byte(key))...)
			}
			return meta.Put([]byte(key), v)
		})
	}
	require.NoError(t, put(value))
	require.NotEmpty(t, old)
	return func() { require.NoError(t, put(old)) }
}

func TestExpiryParentDriftIsLocal(t *testing.T) {
	for _, test := range []struct {
		name        string
		height      int32
		wrongHeight bool
		fast        bool
	}{
		{"before activation", 1, false, false},
		{"activation", 109, true, false},
		{"enforced commitment", 110, false, false},
		{"REAP stale height", 144, true, false},
		{"REAP wrong branch", 144, false, false},
		{"fast add", 144, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newPreviewRPC(t, test.height, 4)
			before := readExpiryForkState(t, s)
			tmpl, err := s.cfg.Generator.NewBlockTemplate(nil)
			require.NoError(t, err)
			block := btcutil.NewBlock(tmpl.Block)
			if test.height == 144 {
				require.Greater(t, len(block.Transactions()), 1)
			}
			key, value := "accumulator-tip-hash", (&chainhash.Hash{0xef}).CloneBytes()
			if test.wrongHeight {
				key = "tip-height"
				value = binary.LittleEndian.AppendUint32(nil, uint32(test.height-1))
			}
			restore := changeExpiryTip(t, s, key, value)
			flags := blockchain.BFNoPoWCheck
			if test.fast {
				flags |= blockchain.BFFastAdd
			}
			accepted, orphan, err := s.cfg.Chain.ProcessBlock(block, flags)
			require.Error(t, err)
			var rule blockchain.RuleError
			require.False(t, errors.As(err, &rule), "local index error marked block invalid: %v", err)
			require.False(t, accepted)
			require.False(t, orphan)
			require.Equal(t, before.Snapshot.TipHash, s.cfg.Chain.BestSnapshot().Hash)
			for _, tip := range s.cfg.Chain.ChainTips() {
				if tip.BlockHash == *block.Hash() {
					require.NotEqual(t, blockchain.StatusInvalid, tip.Status)
				}
			}
			restore()
			require.Equal(t, before, readExpiryForkState(t, s))
			require.NoError(t, s.cfg.Chain.ReconsiderBlock(block.Hash()))
			require.Equal(t, *block.Hash(), readExpiryForkState(t, s).Snapshot.TipHash)
		})
	}
}
