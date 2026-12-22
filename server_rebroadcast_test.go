// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestRebroadcastDelay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input []byte
		want  time.Duration
	}{
		{"earliest", []byte{0, 0}, time.Second},
		{"latest", []byte{7, 7}, 30 * time.Minute},
		{"empty", nil, 5 * time.Minute},
		{"short read", []byte{1}, 5 * time.Minute},
		{"out of range then EOF", []byte{7, 8}, 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, rebroadcastDelay(bytes.NewReader(tc.input)))
		})
	}
}

// Drive the production event loop without sleeping for the five-minute
// initial delay. A schedule callback marks the end of one whole round.
func startRebroadcast(t *testing.T, s *server) func() []relayMsg {
	t.Helper()
	s.modifyRebroadcastInv = make(chan interface{})
	s.relayInv = make(chan relayMsg, 8)
	s.quit = make(chan struct{})
	ticks := make(chan time.Time)
	rescheduled := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.rebroadcast(ticks, func() { rescheduled <- struct{}{} })
	}()
	t.Cleanup(func() {
		close(s.quit)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("rebroadcast worker did not stop")
		}
	})
	return func() []relayMsg {
		t.Helper()
		select {
		case ticks <- time.Now():
		case <-time.After(5 * time.Second):
			t.Fatal("rebroadcast did not start")
		}
		select {
		case <-rescheduled:
		case <-time.After(5 * time.Second):
			t.Fatal("rebroadcast did not finish")
		}
		var relays []relayMsg
		for len(s.relayInv) > 0 {
			relays = append(relays, <-s.relayInv)
		}
		return relays
	}
}

func TestRebroadcastRounds(t *testing.T) {
	s, low, high := inventoryServer(t)
	round := startRebroadcast(t, s)
	require.Empty(t, round())
	first := wire.NewInvVect(wire.InvTypeTx, low.Tx.Hash())
	second := wire.NewInvVect(wire.InvTypeTx, high.Tx.Hash())
	s.AddRebroadcastInventory(first, nil)
	s.AddRebroadcastInventory(first, low)
	s.AddRebroadcastInventory(second, high)
	require.Empty(t, s.relayInv)
	both := []relayMsg{{invVect: *first, data: low}, {invVect: *second, data: high}}
	require.ElementsMatch(t, both, round())
	// No RPC service means confirmations do not modify this queue.
	s.TransactionConfirmed(low.Tx)
	require.ElementsMatch(t, both, round())
	s.rpcServer = &rpcServer{}
	s.TransactionConfirmed(low.Tx)
	s.TransactionConfirmed(low.Tx)
	require.Equal(t, both[1:], round())
	s.RemoveRebroadcastInventory(second)
	require.Empty(t, round())
}

func TestRebroadcastRetiresUnavailableTransactions(t *testing.T) {
	for _, event := range []string{"evicted", "confirmed before add", "witness"} {
		t.Run(event, func(t *testing.T) {
			s, low, high := inventoryServer(t)
			round := startRebroadcast(t, s)
			s.rpcServer = &rpcServer{}
			kind := wire.InvTypeTx
			if event == "witness" {
				kind = wire.InvTypeWitnessTx
			}
			first := wire.NewInvVect(kind, low.Tx.Hash())
			second := wire.NewInvVect(wire.InvTypeTx, high.Tx.Hash())
			s.AddRebroadcastInventory(second, high)
			if event == "confirmed before add" {
				// RPC accepted the transaction, then a block arrived
				// before the RPC handler submitted the rebroadcast.
				s.txMemPool.RemoveTransaction(low.Tx, true)
				s.TransactionConfirmed(low.Tx)
				s.AddRebroadcastInventory(first, low)
			} else {
				s.AddRebroadcastInventory(first, low)
				require.Len(t, round(), 2)
				s.txMemPool.RemoveTransaction(low.Tx, true)
			}
			want := []relayMsg{{invVect: *second, data: high}}
			require.Equal(t, want, round())
			// Restoring the same transaction outside the RPC must
			// not revive a stale rebroadcast request.
			_, err := s.txMemPool.ProcessTransaction(low.Tx, false, false, 0)
			require.NoError(t, err)
			require.Equal(t, want, round())
		})
	}
}

// TransactionConfirmed runs on the sync path. Even when the peer handler
// cannot receive inventory it must be able to cancel the current relay.
func TestRebroadcastBackpressure(t *testing.T) {
	s, low, high := inventoryServer(t)
	s.rpcServer = &rpcServer{}
	s.modifyRebroadcastInv = make(chan interface{})
	s.relayInv = make(chan relayMsg)
	s.quit = make(chan struct{})
	ticks := make(chan time.Time)
	rescheduled := make(chan struct{}, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.rebroadcast(ticks, func() { rescheduled <- struct{}{} })
	}()
	defer func() {
		close(s.quit)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("rebroadcast worker stuck on a relay")
		}
	}()
	first := wire.NewInvVect(wire.InvTypeTx, low.Tx.Hash())
	second := wire.NewInvVect(wire.InvTypeTx, high.Tx.Hash())
	s.AddRebroadcastInventory(first, low)
	ticks <- time.Now()
	// No receiver on relayInv. Update the next round, then retire
	// the transaction still waiting on delivery in the first round.
	updated := make(chan struct{})
	go func() {
		s.AddRebroadcastInventory(second, high)
		s.TransactionConfirmed(low.Tx)
		close(updated)
	}()
	select {
	case <-updated:
	case <-time.After(time.Second):
		t.Fatal("relay backpressure prevented a confirmation")
	}
	select {
	case <-rescheduled:
	case msg := <-s.relayInv:
		t.Fatalf("unexpected first-round relay %v", msg.invVect)
	case <-time.After(time.Second):
		t.Fatal("round remained blocked after cancellation")
	}
	ticks <- time.Now()
	select {
	case msg := <-s.relayInv:
		require.Equal(t, *second, msg.invVect)
		require.Same(t, high, msg.data)
	case <-time.After(time.Second):
		t.Fatal("new submission did not reach the next round")
	}
	<-rescheduled
	// Exit with one more round blocked on delivery.
	ticks <- time.Now()
}
