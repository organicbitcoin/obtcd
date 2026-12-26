// Copyright (c) 2016 The btcsuite developers
// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpctest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/rpcclient"
)

// JoinType is an enum representing a particular type of "node join". A node
// join is a synchronization tool used to wait until a subset of nodes have a
// consistent state with respect to an attribute.
type JoinType uint8

const (
	// Blocks is a JoinType which waits until all nodes share the same
	// block height.
	Blocks JoinType = iota

	// Mempools is a JoinType which blocks until all nodes have identical
	// mempool.
	Mempools
)

const nodeSyncTimeout = time.Minute

// waitForRPC bounds the wait without a receiver goroutine or shutting down a
// shared client. The original buffered future can still accept a late reply.
// Forward the response to a ready future so the typed decoder remains in use.
func waitForRPC[T ~chan *rpcclient.Response](ctx context.Context, future T) T {
	select {
	case <-ctx.Done():
		return rpcclient.NewFutureError(ctx.Err())
	case response := <-future:
		if response == nil {
			return rpcclient.NewFutureError(rpcclient.ErrClientShutdown)
		}
		ready := make(T, 1)
		ready <- response
		return ready
	}
}

// waitForSync makes one immediate observation, then leaves time between
// attempts even if a node answers every request immediately.
func waitForSync(ctx context.Context, check func() (bool, error)) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ok, err := check()
		if err != nil || ok {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// JoinNodes waits up to a minute for all nodes to agree on their best block
// or mempool. Use JoinNodesContext for a different deadline.
func JoinNodes(nodes []*Harness, joinType JoinType) error {
	ctx, cancel := context.WithTimeout(context.Background(), nodeSyncTimeout)
	defer cancel()
	return JoinNodesContext(ctx, nodes, joinType)
}

// JoinNodesContext waits for every node to agree in the same polling pass.
// The block hash and height must both match. Mempool order is unspecified.
func JoinNodesContext(ctx context.Context, nodes []*Harness, joinType JoinType) error {
	if len(nodes) == 0 {
		return fmt.Errorf("no nodes to join")
	}
	if joinType != Blocks && joinType != Mempools {
		return fmt.Errorf("unknown join type %d", joinType)
	}
	for i, h := range nodes {
		if h == nil || h.Client == nil {
			return fmt.Errorf("node %d has no RPC client", i)
		}
	}

	return waitForSync(ctx, func() (bool, error) {
		return nodesMatch(ctx, nodes, joinType)
	})
}

func nodesMatch(ctx context.Context, nodes []*Harness, joinType JoinType) (bool, error) {
	var firstHash chainhash.Hash
	var firstHeight int32
	var firstPool map[chainhash.Hash]int
	for i, h := range nodes {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		switch joinType {
		case Blocks:
			hash, height, err := waitForRPC(ctx, h.Client.GetBestBlockAsync()).Receive()
			if err != nil {
				return false, fmt.Errorf("get best block from node %d: %w", i, err)
			}
			if i == 0 {
				firstHash, firstHeight = *hash, height
			} else if *hash != firstHash || height != firstHeight {
				return false, nil
			}
		case Mempools:
			ids, err := waitForRPC(ctx, h.Client.GetRawMempoolAsync()).Receive()
			if err != nil {
				return false, fmt.Errorf("get mempool from node %d: %w", i, err)
			}
			pool := make(map[chainhash.Hash]int, len(ids))
			for _, id := range ids {
				pool[*id]++
			}
			if i == 0 {
				firstPool = pool
			} else if !maps.Equal(firstPool, pool) {
				return false, nil
			}
		}
	}
	return true, nil
}

// ConnectNode adds a persistent connection from one node to another and waits
// up to a minute for the requested peer to appear.
func ConnectNode(from *Harness, to *Harness) error {
	ctx, cancel := context.WithTimeout(context.Background(), nodeSyncTimeout)
	defer cancel()
	return ConnectNodeContext(ctx, from, to)
}

// ConnectNodeContext waits for the specified peer. Cancelling the wait does
// not remove the persistent peer added by a successful addnode request.
func ConnectNodeContext(ctx context.Context, from, to *Harness) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if from == nil || from.Client == nil || to == nil || to.node == nil ||
		to.node.config == nil || to.P2PAddress() == "" {
		return fmt.Errorf("missing source client or target address")
	}
	target := to.P2PAddress()
	add := from.Client.AddNodeAsync(target, rpcclient.ANAdd)
	if err := waitForRPC(ctx, add).Receive(); err != nil {
		return fmt.Errorf("add peer %s: %w", target, err)
	}

	err := waitForSync(ctx, func() (bool, error) {
		peers, err := waitForRPC(ctx, from.Client.GetPeerInfoAsync()).Receive()
		if err != nil {
			return false, err
		}
		for _, peer := range peers {
			if !peer.Inbound && peer.Addr == target {
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("wait for peer %s: %w", target, err)
	}
	return nil
}

// waitForWallet waits until notifications cover a sampled best block.
func (h *Harness) waitForWallet(timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var height int32
	err := waitForSync(ctx, func() (bool, error) {
		if h.Client.Disconnected() {
			return false, rpcclient.ErrClientShutdown
		}
		// Resample after a reorg so a detached target cannot stall setup.
		hash, tip, err := waitForRPC(ctx, h.Client.GetBestBlockAsync()).Receive()
		if err != nil {
			return false, err
		}
		height = tip
		return h.wallet.syncedThrough(height, hash), nil
	})
	if err != nil {
		return fmt.Errorf("wait for wallet at height %d (current %d): %w",
			height, h.wallet.SyncedHeight(), err)
	}
	return nil
}

// TearDownAll tears down the harnesses active at the time of the call.
func TearDownAll() error {
	var failures []error
	for _, harness := range ActiveHarnesses() {
		if err := harness.TearDown(); err != nil {
			failures = append(failures, err)
		}
	}

	return errors.Join(failures...)
}

// ActiveHarnesses returns a slice of all currently active test harnesses. A
// test harness if considered "active" if it has been created, but not yet torn
// down.
func ActiveHarnesses() []*Harness {
	harnessStateMtx.RLock()
	defer harnessStateMtx.RUnlock()

	activeNodes := make([]*Harness, 0, len(testInstances))
	for _, harness := range testInstances {
		activeNodes = append(activeNodes, harness)
	}

	return activeNodes
}
