// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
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

// Remove a single ordered row, leaving the reverse and both expiry
// mappings intact. The normal scan cannot see the missing row.
func removeOrderedCandidate(t *testing.T, s *rpcServer, pos int) func() {
	t.Helper()
	name := []byte("reap-strict-candidates")
	var key, value []byte
	require.NoError(t, s.cfg.DB.Update(func(tx database.Tx) error {
		bucket := tx.Metadata().Bucket(name)
		cursor := bucket.Cursor()
		require.True(t, cursor.First())
		for i := 0; i < pos; i++ {
			require.True(t, cursor.Next())
		}
		key, value = bytes.Clone(cursor.Key()), bytes.Clone(cursor.Value())
		return bucket.Delete(key)
	}))
	return func() {
		require.NoError(t, s.cfg.DB.Update(func(tx database.Tx) error {
			return tx.Metadata().Bucket(name).Put(key, value)
		}))
	}
}

func TestMissingOrderedReapCandidateIsLocal(t *testing.T) {
	for _, test := range []struct {
		name  string
		pos   int
		flags blockchain.BehaviorFlags
		reorg bool
	}{
		{"first", 0, 0, false},
		{"last", 3, 0, false},
		{"fast add", 1, blockchain.BFFastAdd, false},
		{"staged reorg", 0, 0, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var s *rpcServer
			var msg *wire.MsgBlock
			if test.reorg {
				var fork *rpcServer
				s, fork = expiryFork(t, 142)
				for i := uint64(1); i <= 2; i++ {
					extendExpiryBranch(t, s, i)
					processExpiryBlock(t, s, extendExpiryBranch(t, fork, 100+i), false)
				}
				msg = extendExpiryBranch(t, fork, 103)
			} else {
				s = newPreviewRPC(t, 144, 4)
				tmpl, err := s.cfg.Generator.NewBlockTemplate(nil)
				require.NoError(t, err)
				msg = tmpl.Block
				require.NoError(t, s.cfg.Chain.CheckConnectBlockTemplate(btcutil.NewBlock(msg)))
			}
			require.Len(t, msg.Transactions, 2)
			require.Len(t, msg.Transactions[1].TxIn, 4)
			before := readExpiryForkState(t, s)
			restore := removeOrderedCandidate(t, s, test.pos)
			if !test.reorg && test.pos == 0 {
				// For this shorter prefix the scan still returns enough rows.
				// A mismatched first row must also be treated as local damage.
				_, err := s.cfg.ExpiryIndex.ReapPrefixForBlock(msg.Header.PrevBlock,
					145, msg.Transactions[1].TxIn[:2])
				require.ErrorContains(t, err, "missing ordered REAP candidate")
			}
			block := btcutil.NewBlock(msg)
			accepted, orphan, err := s.cfg.Chain.ProcessBlock(block, blockchain.BFNoPoWCheck|test.flags)
			require.ErrorContains(t, err, "missing ordered REAP candidate")
			var rule blockchain.RuleError
			require.False(t, errors.As(err, &rule))
			require.False(t, accepted)
			require.False(t, orphan)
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
