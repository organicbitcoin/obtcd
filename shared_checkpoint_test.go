// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package main

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/stretchr/testify/require"
)

// Inject an invalid checkpoint only inside the uncommitted writer, after
// the expiry manager has successfully written the new data.
type checkpointFault struct {
	*expiryindex.SharedManager
	action string
	calls  int
}

func (m *checkpointFault) inject(tx database.Tx) error {
	m.calls++
	k := []byte("utxostateconsistency")
	switch m.action {
	case "delete":
		return tx.Metadata().Delete(k)
	case "truncated":
		return tx.Metadata().Put(k, []byte{1, 2})
	case "different":
		return tx.Metadata().Put(k, make([]byte, 32))
	case "route":
		table := tx.Metadata().Bucket([]byte("shared-heights-by-tx-prefix-v1"))
		c := table.Cursor()
		for c.First() {
			if err := table.Delete(append([]byte(nil), c.Key()...)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *checkpointFault) ConnectBlock(tx database.Tx, b *btcutil.Block, spent []blockchain.SpentTxOut) error {
	if err := m.SharedManager.ConnectBlock(tx, b, spent); err != nil {
		return err
	}
	return m.inject(tx)
}

func (m *checkpointFault) DisconnectBlock(tx database.Tx, b *btcutil.Block, spent []blockchain.SpentTxOut) error {
	if err := m.SharedManager.DisconnectBlock(tx, b, spent); err != nil {
		return err
	}
	return m.inject(tx)
}

func checkpointFaultChain(t *testing.T, dst string) (*server, *checkpointFault) {
	t.Helper()
	p := &chaincfg.ObtcRegTestParams
	db, err := sharedutxo.Open(dst, p)
	require.NoError(t, err)
	idx, err := expiryindex.NewExpiryIndex(db, p)
	require.NoError(t, err)
	m := &checkpointFault{SharedManager: &expiryindex.SharedManager{ExpiryIndex: idx}}
	c, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: p, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
		IndexManager: m, ReapPrefixSource: idx, Prune: 1536 << 20,
		IndexManagerSetup: func(c *blockchain.BlockChain) error {
			idx.SetChainAccessor(blockchain.NewExpiryChainAccessor(c))
			return nil
		},
	})
	require.NoError(t, err)
	return &server{db: db, chain: c, expiryIndex: idx, chainParams: p}, m
}

func TestSharedLateCheckpoint(t *testing.T) {
	var one, two *btcutil.Block
	var ref1, ref2 sharedResult
	withRestartNode(t, sharedArgs(t, false), func(s *server) {
		one = generateRestartBlocks(t, s, 1)
		ref1 = sharedRead(t, s)
		two = generateRestartBlocks(t, s, 1)
		ref2 = sharedRead(t, s)
	})
	for _, step := range []string{"extend", "detach"} {
		for _, fault := range []string{"delete", "truncated", "different", "route"} {
			t.Run(step+"-"+fault, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "node")
				s, m := checkpointFaultChain(t, path)
				process := func(b *btcutil.Block) error {
					_, _, err := s.chain.ProcessBlock(btcutil.NewBlock(b.MsgBlock().Copy()), blockchain.BFNone)
					return err
				}
				require.NoError(t, process(one))
				want, next := ref1, ref2
				if step == "detach" {
					require.NoError(t, process(two))
					want, next = ref2, ref1
				}
				act := func() error {
					if step == "extend" {
						return process(two)
					}
					return s.chain.InvalidateBlock(two.Hash())
				}
				require.Equal(t, want, sharedRead(t, s))
				prev := m.calls
				m.action = fault
				err := act()
				require.Equal(t, prev+1, m.calls)
				require.Error(t, err)
				var rule blockchain.RuleError
				require.False(t, errors.As(err, &rule))
				if fault == "delete" || fault == "different" {
					require.ErrorContains(t, err, "changed shared UTXO checkpoint")
				}
				if fault == "truncated" {
					require.ErrorContains(t, err, "corrupt UTXO state consistency")
				}
				require.Equal(t, want, sharedRead(t, s))
				require.NoError(t, s.db.Close())
				s, m = checkpointFaultChain(t, path)
				require.Equal(t, want, sharedRead(t, s))
				require.NoError(t, act())
				require.Equal(t, next, sharedRead(t, s))
				require.NoError(t, s.db.Close())
				s, _ = checkpointFaultChain(t, path)
				require.Equal(t, next, sharedRead(t, s))
				require.NoError(t, s.db.Close())
			})
		}
	}
}
