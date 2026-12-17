package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type relayCounter struct {
	PeerNotifier
	count int
}

func (c *relayCounter) RelayInventory(*wire.InvVect, interface{}) { c.count++ }

func TestNotificationsDuringSyncPeerChange(t *testing.T) {
	params := chaincfg.SimNetParams
	genesis := *params.GenesisBlock
	genesis.Header.Timestamp = time.Now().Truncate(time.Second)
	hash := genesis.BlockHash()
	params.GenesisBlock = &genesis
	params.GenesisHash = &hash
	sm := newTestSyncManager(t, &params)
	require.True(t, sm.current())
	counter := &relayCounter{}
	sm.peerNotifier = counter

	// Chain notifications may run outside the block handler, for
	// example when a caller changes the active chain via RPC.
	notification := &blockchain.Notification{Type: blockchain.NTBlockAccepted, Data: btcutil.NewBlock(&genesis)}
	const rounds = 32
	start := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-start
		for i := 0; i < rounds; i++ {
			sm.handleBlockchainNotification(notification)
		}
	}()
	close(start)
	for i := 0; i < rounds; i++ {
		sm.updateSyncPeer(false)
	}
	<-done
	require.Equal(t, rounds, counter.count)

	// A selected peer ahead of the local chain suppresses relaying.
	// Clearing the selection restores the chain's own current status.
	ahead := peer.NewInboundPeer(newPeerConfig(&params, wire.SFNodeNetwork, 0))
	ahead.UpdateLastBlockHeight(2)
	sm.syncPeer.Store(ahead)
	sm.handleBlockchainNotification(notification)
	require.Equal(t, rounds, counter.count)
	sm.updateSyncPeer(false)
	sm.handleBlockchainNotification(notification)
	require.Equal(t, rounds+1, counter.count)
}
