// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package peer

import (
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func waitForPeerSignal(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func negotiatingPeer(t *testing.T) (*Peer, func()) {
	t.Helper()
	negotiating, abort := make(chan struct{}), make(chan struct{})
	p, err := NewOutboundPeer(&Config{
		NewestBlock: func() (*chainhash.Hash, int32, error) {
			close(negotiating)
			<-abort
			return nil, 0, errors.New("stop negotiation")
		},
	}, "127.0.0.1:18577")
	require.NoError(t, err)
	local, remote := net.Pipe()
	finish := sync.OnceFunc(func() { close(abort) })
	t.Cleanup(func() { finish(); p.Disconnect(); remote.Close() })
	p.AssociateConnection(local)
	waitForPeerSignal(t, negotiating, "negotiation")
	require.True(t, p.Connected())
	return p, finish
}

// During negotiation Connected is true but no queue handler is running.
func TestNegotiationFailureCompletesOutput(t *testing.T) {
	p, abort := negotiatingPeer(t)
	done := make(chan struct{}, 2)
	p.QueueMessage(wire.NewMsgPing(1), done)
	p.QueueMessageWithEncoding(wire.NewMsgPing(2), nil, wire.WitnessEncoding)
	p.QueueInventory(wire.NewInvVect(wire.InvTypeBlock, &chainhash.Hash{1}))
	abort()
	waitForPeerSignal(t, p.quit, "disconnect")
	waitForPeerSignal(t, done, "queued output completion")
	waitForPeerSignal(t, p.queueQuit, "queue cleanup")
	require.Empty(t, done)
	require.Empty(t, p.outputQueue)
	require.Empty(t, p.outputInvChan)
}

func TestDisconnectReleasesQueuedSenders(t *testing.T) {
	// Hold negotiation open until the send queues are full, then
	// disconnect concurrently with further producers.
	p, abort := negotiatingPeer(t)
	iv := wire.NewInvVect(wire.InvTypeTx, &chainhash.Hash{1})
	for i := 0; i < cap(p.outputQueue); i++ {
		p.QueueMessage(wire.NewMsgPing(uint64(i)), nil)
	}
	for i := 0; i < cap(p.outputInvChan); i++ {
		p.QueueInventory(iv)
	}

	const senders = 8
	var started, finished sync.WaitGroup
	started.Add(2 * senders)
	finished.Add(2 * senders)
	var replies [senders]chan struct{}
	for i := range replies {
		replies[i] = make(chan struct{}, 2)
		go func(done chan struct{}) {
			defer finished.Done()
			started.Done()
			p.QueueMessageWithEncoding(wire.NewMsgPing(3), done, wire.WitnessEncoding)
		}(replies[i])
		go func() {
			defer finished.Done()
			started.Done()
			p.QueueInventory(iv)
		}()
	}
	started.Wait()
	// Even if a negotiation callback has not returned, disconnect
	// must release producers and complete accepted messages.
	p.Disconnect()
	allDone := make(chan struct{})
	go func() { finished.Wait(); close(allDone) }()
	waitForPeerSignal(t, allDone, "blocked producers")
	waitForPeerSignal(t, p.queueQuit, "queue cleanup")
	abort()
	for _, done := range replies {
		waitForPeerSignal(t, done, "message completion")
		require.Empty(t, done)
	}
	require.Empty(t, p.outputQueue)
	require.Empty(t, p.outputInvChan)
	// An unbuffered reply must work even when its receiver starts
	// after QueueMessage returns.
	done := make(chan struct{})
	p.QueueMessage(wire.NewMsgPing(4), done)
	waitForPeerSignal(t, done, "post-disconnect message completion")
}

type signalWriteConn struct {
	net.Conn
	started chan struct{}
	once    sync.Once
}

func (c *signalWriteConn) Write(buf []byte) (int, error) {
	c.once.Do(func() { close(c.started) })
	return c.Conn.Write(buf)
}

func TestDisconnectCompletesActiveAndPendingOutput(t *testing.T) {
	p := inventoryPeer()
	local, remote := net.Pipe()
	conn := &signalWriteConn{Conn: local, started: make(chan struct{})}
	p.conn = conn
	t.Cleanup(func() { p.Disconnect(); remote.Close() })
	go p.queueHandler()
	go p.outHandler()

	// Do not read from the other end. The first message is being
	// written while the rest are queued behind it.
	var replies [outputBufferSize + 2]chan struct{}
	for i := range replies {
		replies[i] = make(chan struct{}, 2)
		p.QueueMessage(wire.NewMsgPing(uint64(i)), replies[i])
		if i == 0 {
			waitForPeerSignal(t, conn.started, "first write")
		}
	}
	p.Disconnect()
	waitForPeerSignal(t, p.outQuit, "writer cleanup")
	for _, done := range replies {
		require.Len(t, done, 1)
	}
	require.Empty(t, p.outputQueue)
	require.Empty(t, p.sendQueue)
}

func TestInboundAddressFailureStopsQueue(t *testing.T) {
	p := NewInboundPeer(&Config{})
	// The address returned by net.Pipe has no host or port.
	local, remote := net.Pipe()
	defer remote.Close()
	p.AssociateConnection(local)
	waitForPeerSignal(t, p.quit, "disconnect")
	waitForPeerSignal(t, p.queueQuit, "startup cleanup")
	require.False(t, p.Connected())
}
