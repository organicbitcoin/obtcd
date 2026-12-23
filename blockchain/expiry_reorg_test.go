// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"errors"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// reorgProbe records the exact sequence in a disposable database transaction.
// It returns a local storage error at one selected step, including rollback.
type reorgProbe struct {
	database.DB
	staticReapPrefixSource
	stop        string
	trace       []string
	err         error
	rollbackErr error
	tip         chainhash.Hash
	height      int32
}

type probeTx struct {
	database.Tx
	p *reorgProbe
}

func (p *reorgProbe) step(name string) error {
	p.trace = append(p.trace, name)
	if p.stop == name {
		return p.err
	}
	return nil
}

func (p *reorgProbe) Begin(writable bool) (database.Tx, error) {
	if err := p.step("begin"); err != nil {
		return nil, err
	}
	tx, err := p.DB.Begin(writable)
	if err != nil {
		return nil, err
	}
	return &probeTx{tx, p}, nil
}

func (tx *probeTx) Rollback() error {
	if err := tx.Tx.Rollback(); err != nil {
		return err
	}
	if err := tx.p.step("rollback"); err != nil {
		return err
	}
	return tx.p.rollbackErr
}

type probeView struct {
	*reorgProbe
	tx database.Tx
}

var probeMarker = []byte("test-reorg-work")

func (p *reorgProbe) NewReorgView(tx database.Tx, tip chainhash.Hash, height int32) (ExpiryReorgView, error) {
	p.tip, p.height = tip, height
	if err := tx.Metadata().Put(probeMarker, tip[:]); err != nil {
		return nil, err
	}
	if err := p.step("view"); err != nil {
		return nil, err
	}
	return &probeView{p, tx}, nil
}

func (v *probeView) move(name string, h int32, from, to chainhash.Hash) error {
	if string(v.tx.Metadata().Get(probeMarker)) != string(from[:]) {
		return errors.New("out of order reorg")
	}
	if err := v.tx.Metadata().Put(probeMarker, to[:]); err != nil {
		return err
	}
	return v.step(fmt.Sprintf("%s%d", name, h))
}

func (v *probeView) Detach(b *btcutil.Block, _ []SpentTxOut) error {
	return v.move("-", b.Height(), *b.Hash(), b.MsgBlock().Header.PrevBlock)
}

func (v *probeView) Attach(b *btcutil.Block) error {
	return v.move("+", b.Height(), b.MsgBlock().Header.PrevBlock, *b.Hash())
}

func TestExpiryReorgPreflightRetry(t *testing.T) {
	sequence := []string{"begin", "view", "-4", "-3", "-2", "+2", "+3", "+4", "+5", "rollback"}
	for i, stop := range sequence {
		t.Run(stop, func(t *testing.T) {
			chain, p, done := utxoCacheTestChain(t.Name())
			defer done()
			active := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 4, 1)
			side := branchBlocks(t, chain, active[0], 3, 2)
			next, _, err := newBlock(chain, side[2], nil)
			require.NoError(t, err)
			branch := append(side, next)
			before := *chain.BestSnapshot()
			var events []chainhash.Hash
			chain.Subscribe(func(n *Notification) {
				if n.Type == NTBlockConnected || n.Type == NTBlockDisconnected {
					events = append(events, *n.Data.(*btcutil.Block).Hash())
				}
			})
			probe := &reorgProbe{DB: chain.db, stop: stop, err: errors.New("temporary index failure")}
			chain.db = probe
			chain.reapPrefixSource = probe
			main, orphan, err := chain.ProcessBlock(next, BFNoPoWCheck)
			require.ErrorIs(t, err, probe.err)
			require.False(t, main || orphan)
			require.Empty(t, events)
			want := append([]string(nil), sequence[:i+1]...)
			if i > 0 && stop != "rollback" {
				want = append(want, "rollback")
			}
			require.Equal(t, want, probe.trace)
			require.Equal(t, before, *chain.BestSnapshot())
			assertBestRecord(t, chain)
			checkRollback := func() {
				t.Helper()
				require.NoError(t, chain.db.View(func(tx database.Tx) error {
					require.Nil(t, tx.Metadata().Get(probeMarker))
					return nil
				}))
			}
			checkRollback()
			// A temporary view error and a failed rollback can occur
			// together. The latter still needs to stop the node.
			if stop == "+3" {
				cause := database.Error{ErrorCode: database.ErrCorruption, Description: "rollback failed"}
				probe.trace = nil
				probe.rollbackErr = cause
				err := chain.ReconsiderBlock(next.Hash())
				require.ErrorIs(t, err, probe.err)
				require.ErrorIs(t, err, cause)
				require.True(t, database.IsStorageUnavailable(err))
				require.Equal(t, want, probe.trace)
				require.Equal(t, before, *chain.BestSnapshot())
				require.Empty(t, events)
				checkRollback()
				probe.rollbackErr = nil
			}
			for _, b := range branch {
				assertBranchStatus(t, chain, b, false)
				require.False(t, chain.index.NodeStatus(chain.index.LookupNode(b.Hash())).KnownValid())
			}

			probe.stop = ""
			probe.trace = nil
			require.NoError(t, chain.ReconsiderBlock(next.Hash()))
			require.Equal(t, sequence, probe.trace)
			require.Equal(t, before.Hash, probe.tip)
			require.Equal(t, before.Height, probe.height)
			require.Equal(t, *next.Hash(), chain.BestSnapshot().Hash)
			assertBestRecord(t, chain)
			checkRollback()
			var wantEvents []chainhash.Hash
			for i := 3; i > 0; i-- {
				wantEvents = append(wantEvents, *active[i].Hash())
			}
			for _, b := range branch {
				wantEvents = append(wantEvents, *b.Hash())
				require.True(t, chain.MainChainHasBlock(b.Hash()))
			}
			require.Equal(t, wantEvents, events)
		})
	}
}
