// Copyright (c) 2013-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"fmt"
	"slices"
	"sync"
)

// NotificationType represents the type of a notification message.
type NotificationType int

// NotificationCallback is used for a caller to provide a callback for
// notifications about various chain events.
type NotificationCallback func(*Notification)

// Constants for the type of a notification message.
const (
	// NTBlockAccepted indicates the associated block was accepted into
	// the block chain.  Note that this does not necessarily mean it was
	// added to the main chain.  For that, use NTBlockConnected.
	NTBlockAccepted NotificationType = iota

	// NTBlockConnected indicates the associated block was connected to the
	// main chain.
	NTBlockConnected

	// NTBlockDisconnected indicates the associated block was disconnected
	// from the main chain.
	NTBlockDisconnected
)

// notificationTypeStrings is a map of notification types back to their constant
// names for pretty printing.
var notificationTypeStrings = map[NotificationType]string{
	NTBlockAccepted:     "NTBlockAccepted",
	NTBlockConnected:    "NTBlockConnected",
	NTBlockDisconnected: "NTBlockDisconnected",
}

// String returns the NotificationType in human-readable form.
func (n NotificationType) String() string {
	if s, ok := notificationTypeStrings[n]; ok {
		return s
	}
	return fmt.Sprintf("Unknown Notification Type (%d)", int(n))
}

// Notification defines notification that is sent to the caller via the callback
// function provided during the call to New and consists of a notification type
// as well as associated data that depends on the type as follows:
//   - NTBlockAccepted:     *btcutil.Block
//   - NTBlockConnected:    *btcutil.Block
//   - NTBlockDisconnected: *btcutil.Block
type Notification struct {
	Type NotificationType
	Data interface{}
}

// NotificationSubscription tracks a single registration, even when the
// same callback is registered multiple times. It must not be copied.
type NotificationSubscription struct {
	mu       sync.Mutex
	chain    *BlockChain
	callback NotificationCallback
	running  int
	done     chan struct{}
}

// Subscribe registers a callback for the lifetime of the chain.
func (b *BlockChain) Subscribe(callback NotificationCallback) {
	b.SubscribeWithCancel(callback)
}

// SubscribeWithCancel registers a callback and returns a handle for
// retiring it. Registrations made during delivery start with the next
// event. Callbacks for a single event run in registration order.
func (b *BlockChain) SubscribeWithCancel(callback NotificationCallback) *NotificationSubscription {
	if callback == nil {
		return &NotificationSubscription{}
	}
	s := &NotificationSubscription{chain: b, callback: callback}
	b.notificationsLock.Lock()
	b.notifications = append(b.notifications, s)
	b.notificationsLock.Unlock()
	return s
}

// Cancel prevents new calls and returns a channel closed when all calls
// already in progress have finished. It is safe to cancel repeatedly and
// from a callback. A callback must return before waiting for its own
// cancellation to complete.
func (s *NotificationSubscription) Cancel() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done != nil {
		return s.done
	}

	s.done = make(chan struct{})
	if b := s.chain; b != nil {
		b.notificationsLock.Lock()
		if i := slices.Index(b.notifications, s); i >= 0 {
			b.notifications = slices.Concat(b.notifications[:i], b.notifications[i+1:])
		}
		b.notificationsLock.Unlock()
		s.chain = nil
		s.callback = nil
	}
	if s.running == 0 {
		close(s.done)
	}
	return s.done
}

func (s *NotificationSubscription) deliver(n *Notification) {
	s.mu.Lock()
	callback := s.callback
	if callback == nil {
		s.mu.Unlock()
		return
	}
	s.running++
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.running--
		if s.running == 0 && s.done != nil {
			close(s.done)
		}
		s.mu.Unlock()
	}()
	callback(n)
}

// sendNotification takes a snapshot of the subscriber list. Each
// registration checks for cancellation before calling application code.
func (b *BlockChain) sendNotification(typ NotificationType, data interface{}) {
	n := Notification{Type: typ, Data: data}
	b.notificationsLock.RLock()
	list := b.notifications
	b.notificationsLock.RUnlock()
	for _, subscriber := range list {
		subscriber.deliver(&n)
	}
}
