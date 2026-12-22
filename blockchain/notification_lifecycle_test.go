// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

// Registering from a callback affects the next event. Delivery must
// never hold the registry lock across application code.
func TestSubscribeDuringDelivery(t *testing.T) {
	chain := &BlockChain{}
	var calls []string
	chain.Subscribe(func(n *Notification) {
		calls = append(calls, "first")
		if n.Type == NTBlockConnected {
			chain.Subscribe(func(*Notification) { calls = append(calls, "later") })
		}
	})
	chain.Subscribe(func(*Notification) { calls = append(calls, "second") })
	finished := make(chan struct{})
	go func() {
		chain.sendNotification(NTBlockConnected, nil)
		chain.sendNotification(NTBlockDisconnected, nil)
		close(finished)
	}()
	select {
	case <-finished:
		require.Equal(t, []string{"first", "second", "first", "second", "later"}, calls)
	case <-time.After(time.Second):
		t.Fatal("subscription blocked inside a callback")
	}
}

func TestNotificationCancel(t *testing.T) {
	chain := &BlockChain{}
	var calls []string
	var self, later *NotificationSubscription
	self = chain.SubscribeWithCancel(func(*Notification) {
		calls = append(calls, "first")
		select {
		case <-self.Cancel():
			t.Error("active callback reported completion early")
		default:
		}
		<-later.Cancel()
	})
	duplicate := func(*Notification) { calls = append(calls, "duplicate") }
	later = chain.SubscribeWithCancel(duplicate)
	keep := chain.SubscribeWithCancel(duplicate)
	chain.sendNotification(NTBlockConnected, nil)
	chain.sendNotification(NTBlockDisconnected, nil)
	require.Equal(t, []string{"first", "duplicate", "duplicate"}, calls)
	require.Same(t, keep, chain.notifications[0])
	require.Len(t, chain.notifications, 1)
	require.Nil(t, self.callback)
	require.Nil(t, self.chain)
	require.Equal(t, self.Cancel(), self.Cancel())
	select {
	case <-self.Cancel():
	default:
		t.Fatal("cancellation did not finish")
	}
	<-keep.Cancel()
	<-chain.SubscribeWithCancel(nil).Cancel()
	require.Empty(t, chain.notifications)
}

func TestNotificationCancelWaitsForEveryCall(t *testing.T) {
	chain := &BlockChain{}
	const count = 8
	entered := make(chan struct{}, count)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var calls atomic.Int32
	sub := chain.SubscribeWithCancel(func(*Notification) {
		calls.Add(1)
		entered <- struct{}{}
		<-release
	})
	var workers sync.WaitGroup
	for range count {
		workers.Add(1)
		go func() {
			defer workers.Done()
			chain.sendNotification(NTBlockConnected, nil)
		}()
	}
	for range count {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("notification delivery serialized across events")
		}
	}
	waiters := make(chan (<-chan struct{}), count)
	for range count {
		go func() { waiters <- sub.Cancel() }()
	}
	done := <-waiters
	for i := 1; i < count; i++ {
		require.Equal(t, done, <-waiters)
	}
	select {
	case <-done:
		t.Fatal("cancel returned completion while callbacks were running")
	default:
	}
	unblock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancel failed to release waiters")
	}
	workers.Wait()
	chain.sendNotification(NTBlockAccepted, nil)
	require.EqualValues(t, count, calls.Load())
	require.Empty(t, chain.notifications)
}

func TestNotificationCancelAfterPanic(t *testing.T) {
	chain := &BlockChain{}
	sub := chain.SubscribeWithCancel(func(*Notification) { panic("callback stopped") })
	require.PanicsWithValue(t, "callback stopped", func() { chain.sendNotification(NTBlockAccepted, nil) })
	select {
	case <-sub.Cancel():
	default:
		t.Fatal("callback panic prevented cancellation")
	}
	require.Empty(t, chain.notifications)
}

func TestConcurrentNotificationRegistration(t *testing.T) {
	chain := &BlockChain{}
	var permanent atomic.Int32
	chain.Subscribe(func(*Notification) { permanent.Add(1) })
	const rounds = 128
	var group sync.WaitGroup
	for range 4 {
		group.Add(2)
		go func() {
			defer group.Done()
			for range rounds {
				chain.sendNotification(NTBlockConnected, nil)
			}
		}()
		go func() {
			defer group.Done()
			for range rounds {
				var closed atomic.Bool
				sub := chain.SubscribeWithCancel(func(*Notification) {
					if closed.Load() {
						t.Error("event delivered after cancellation completed")
					}
				})
				<-sub.Cancel()
				closed.Store(true)
			}
		}()
	}
	group.Wait()
	require.EqualValues(t, 4*rounds, permanent.Load())
	require.Len(t, chain.notifications, 1)
}

// A callback can retain its notification for asynchronous delivery. Reusing
// that envelope for another subscriber lets one consumer alter the other's
// type and payload, even though neither changes the block itself.
func TestNotificationIndependentDelivery(t *testing.T) {
	chain := &BlockChain{}
	block := btcutil.NewBlock(chaincfg.ObtcRegTestParams.GenesisBlock)
	var first, second, third *Notification
	chain.Subscribe(func(n *Notification) {
		first = n
		n.Type = NTBlockDisconnected
		n.Data = nil
	})
	chain.Subscribe(func(n *Notification) { second = n })
	chain.Subscribe(func(n *Notification) { third = n })
	chain.sendNotification(NTBlockConnected, block)
	require.NotSame(t, first, second)
	require.NotSame(t, second, third)
	require.Equal(t, NTBlockConnected, second.Type)
	require.Same(t, block, second.Data)
	second.Data = nil
	require.Equal(t, NTBlockConnected, third.Type)
	require.Same(t, block, third.Data)
}
