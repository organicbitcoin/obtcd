// Copyright (c) 2013-2017 The btcsuite developers
// Copyright (c) 2025-2026 The OBTC developers
// Copyright (c) 2015-2018 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/addrmgr"
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/bloom"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/connmgr"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/mining/cpuminer"
	"github.com/btcsuite/btcd/netsync"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/decred/dcrd/lru"
)

const (
	// defaultServices describes the default services that are supported by
	// the server.
	defaultServices = wire.SFNodeNetwork | wire.SFNodeNetworkLimited |
		wire.SFNodeBloom | wire.SFNodeWitness | wire.SFNodeCF | wire.SFNodeP2PV2

	// defaultRequiredServices describes the default services that are
	// required to be supported by outbound peers.
	defaultRequiredServices = wire.SFNodeNetwork

	// defaultTargetOutbound is the default number of outbound peers to target.
	defaultTargetOutbound = 8

	// connectionRetryInterval is the base amount of time to wait in between
	// retries when connecting to persistent peers.  It is adjusted by the
	// number of retries such that there is a retry backoff.
	connectionRetryInterval = time.Second * 5
)

var (
	// userAgentName is the user agent name and is used to help identify
	// ourselves to other bitcoin peers.
	userAgentName = "btcd"

	// userAgentVersion is the user agent version and is used to help
	// identify ourselves to other bitcoin peers.
	userAgentVersion = fmt.Sprintf("%d.%d.%d", appMajor, appMinor, appPatch)
)

// onionAddr implements the net.Addr interface and represents a tor address.
type onionAddr struct {
	addr string
}

// String returns the onion address.
//
// This is part of the net.Addr interface.
func (oa *onionAddr) String() string {
	return oa.addr
}

// Network returns "onion".
//
// This is part of the net.Addr interface.
func (oa *onionAddr) Network() string {
	return "onion"
}

// Ensure onionAddr implements the net.Addr interface.
var _ net.Addr = (*onionAddr)(nil)

// simpleAddr implements the net.Addr interface with two struct fields
type simpleAddr struct {
	net, addr string
}

// String returns the address.
//
// This is part of the net.Addr interface.
func (a simpleAddr) String() string {
	return a.addr
}

// Network returns the network.
//
// This is part of the net.Addr interface.
func (a simpleAddr) Network() string {
	return a.net
}

// Ensure simpleAddr implements the net.Addr interface.
var _ net.Addr = simpleAddr{}

// broadcastMsg provides the ability to house a bitcoin message to be broadcast
// to all connected peers except specified excluded peers.
type broadcastMsg struct {
	message      wire.Message
	excludePeers []*serverPeer
}

// broadcastInventoryAdd is a type used to declare that the InvVect it contains
// needs to be added to the rebroadcast map
type broadcastInventoryAdd relayMsg

// broadcastInventoryDel is a type used to declare that the InvVect it contains
// needs to be removed from the rebroadcast map
type broadcastInventoryDel wire.InvVect

// relayMsg packages an inventory vector along with the newly discovered
// inventory so the relay has access to that information.
type relayMsg struct {
	invVect wire.InvVect
	data    interface{}
}

// updatePeerHeightsMsg is a message sent from the blockmanager to the server
// after a new block has been accepted. The purpose of the message is to update
// the heights of peers that were known to announce the block before we
// connected it to the main chain or recognized it as an orphan. With these
// updates, peer heights will be kept up to date, allowing for fresh data when
// selecting sync peer candidacy.
type updatePeerHeightsMsg struct {
	newHash    chainhash.Hash
	newHeight  int32
	originPeer *peer.Peer
}

// peerState maintains state of inbound, persistent, outbound peers as well
// as banned peers and outbound groups.
type peerState struct {
	inboundPeers    map[int32]*serverPeer
	outboundPeers   map[int32]*serverPeer
	persistentPeers map[int32]*serverPeer
	banned          map[string]time.Time
	outboundGroups  map[string]int
}

// Count returns the count of all known peers.
func (ps *peerState) Count() int {
	return len(ps.inboundPeers) + len(ps.outboundPeers) +
		len(ps.persistentPeers)
}

// expireBans releases addresses even when the host never reconnects.
// Admission also checks the exact deadline between maintenance ticks.
func (ps *peerState) expireBans(now time.Time) {
	for host, until := range ps.banned {
		if !now.Before(until) {
			delete(ps.banned, host)
		}
	}
}

// releaseOutboundGroup balances the increment in handleAddPeerMsg.
// Remove idle groups so the map tracks active peers across reconnects.
func (ps *peerState) releaseOutboundGroup(sp *serverPeer) {
	key := addrmgr.GroupKey(sp.NA())
	if ps.outboundGroups[key] <= 1 {
		delete(ps.outboundGroups, key)
		return
	}
	ps.outboundGroups[key]--
}

// forAllOutboundPeers is a helper function that runs closure on all outbound
// peers known to peerState.
func (ps *peerState) forAllOutboundPeers(closure func(sp *serverPeer)) {
	for _, e := range ps.outboundPeers {
		closure(e)
	}
	for _, e := range ps.persistentPeers {
		closure(e)
	}
}

// forAllPeers is a helper function that runs closure on all peers known to
// peerState.
func (ps *peerState) forAllPeers(closure func(sp *serverPeer)) {
	for _, e := range ps.inboundPeers {
		closure(e)
	}
	ps.forAllOutboundPeers(closure)
}

// cfHeaderKV is a tuple of a filter header and its associated block hash. The
// struct is used to cache cfcheckpt responses.
type cfHeaderKV struct {
	blockHash    chainhash.Hash
	filterHeader chainhash.Hash
}

// server provides a bitcoin server for handling communications to and from
// bitcoin peers.
type server struct {
	// The following variables must only be used atomically.
	// Putting the uint64s first makes them 64-bit aligned for 32-bit systems.
	bytesReceived uint64 // Total bytes received from all peers since start.
	bytesSent     uint64 // Total bytes sent by all peers since start.
	started       int32
	shutdown      int32

	// Serializes startup and worker registration with shutdown.
	lifecycleMu   sync.Mutex
	shutdownSched bool
	startupTime   int64

	chainParams          *chaincfg.Params
	addrManager          *addrmgr.AddrManager
	connManager          *connmgr.ConnManager
	sigCache             *txscript.SigCache
	hashCache            *txscript.HashCache
	rpcServer            *rpcServer
	syncManager          *netsync.SyncManager
	chain                *blockchain.BlockChain
	txMemPool            *mempool.TxPool
	cpuMiner             *cpuminer.CPUMiner
	modifyRebroadcastInv chan interface{}
	p2pDowngrader        *peer.P2PDowngrader
	newPeers             chan *serverPeer
	donePeers            chan *serverPeer
	banPeers             chan *serverPeer
	query                chan interface{}
	relayInv             chan relayMsg
	broadcast            chan broadcastMsg
	peerHeightsUpdate    chan updatePeerHeightsMsg
	wg                   sync.WaitGroup
	quit                 chan struct{}
	shutdownDone         chan struct{}
	shutdownErr          error // Published by closing shutdownDone.
	peerStopErr          error // Set by peerHandler before wg.Done, read after wg.Wait.
	mappingStopErr       error // Set by upnpUpdateThread before wg.Done.
	nat                  NAT
	db                   database.DB
	timeSource           blockchain.MedianTimeSource
	services             wire.ServiceFlag

	// Persistent targets outlive their current socket. They are registered
	// during construction or by the peer handler, which is the only
	// goroutine accessing this map once the server starts.
	persistentRequests map[*connmgr.ConnReq]string

	// The following fields are used for optional indexes.  They will be nil
	// if the associated index is not enabled.  These fields are set during
	// initial creation of the server and never changed afterwards, so they
	// do not need to be protected for concurrent access.
	txIndex     *indexers.TxIndex
	addrIndex   *indexers.AddrIndex
	cfIndex     *indexers.CfIndex
	expiryIndex *expiryindex.ExpiryIndex

	// The fee estimator keeps track of how long transactions are left in
	// the mempool before they are mined into blocks.
	feeEstimator *mempool.FeeEstimator

	// cfCheckptCaches stores a cached slice of filter headers for cfcheckpt
	// messages for each filter type.
	cfCheckptCaches    map[wire.FilterType][]cfHeaderKV
	cfCheckptCachesMtx sync.RWMutex

	// agentBlacklist is a list of blacklisted substrings by which to filter
	// user agents.
	agentBlacklist []string

	// agentWhitelist is a list of whitelisted user agent substrings, no
	// whitelisting will be applied if the list is empty or nil.
	agentWhitelist []string
}

// serverPeer extends the peer to maintain state shared by the server and
// the blockmanager.
type serverPeer struct {
	// The following variables must only be used atomically
	feeFilter int64

	*peer.Peer

	connReq        *connmgr.ConnReq
	server         *server
	persistent     bool
	continueHash   *chainhash.Hash
	relayMtx       sync.Mutex
	disableRelayTx bool
	sentAddrs      bool
	isWhitelisted  bool
	filter         *bloom.Filter
	addressesMtx   sync.RWMutex
	knownAddresses lru.Cache
	banScore       connmgr.DynamicBanScore
	quit           chan struct{}

	// Only the peer handler changes syncRegistered. Closing admitted
	// releases negotiation once NewPeer is ahead of any data messages.
	syncRegistered bool
	admitted       chan struct{}

	// The following chans are used to sync blockmanager and server.
	txProcessed    chan struct{}
	blockProcessed chan struct{}
}

// newServerPeer returns a new serverPeer instance. The peer needs to be set by
// the caller.
func newServerPeer(s *server, isPersistent bool) *serverPeer {
	return &serverPeer{
		server:         s,
		persistent:     isPersistent,
		filter:         bloom.LoadFilter(nil),
		knownAddresses: lru.NewCache(5000),
		admitted:       make(chan struct{}),
		quit:           make(chan struct{}),
		txProcessed:    make(chan struct{}, 1),
		blockProcessed: make(chan struct{}, 1),
	}
}

// newestBlock returns the current best block hash and height using the format
// required by the configuration for the peer package.
func (sp *serverPeer) newestBlock() (*chainhash.Hash, int32, error) {
	best := sp.server.chain.BestSnapshot()
	return &best.Hash, best.Height, nil
}

// addKnownAddresses adds the given addresses to the set of known addresses to
// the peer to prevent sending duplicate addresses.
func (sp *serverPeer) addKnownAddresses(addresses []*wire.NetAddressV2) {
	sp.addressesMtx.Lock()
	for _, na := range addresses {
		sp.knownAddresses.Add(addrmgr.NetAddressKey(na))
	}
	sp.addressesMtx.Unlock()
}

// setDisableRelayTx toggles relaying of transactions for the given peer.
// It is safe for concurrent access.
func (sp *serverPeer) setDisableRelayTx(disable bool) {
	sp.relayMtx.Lock()
	sp.disableRelayTx = disable
	sp.relayMtx.Unlock()
}

// relayTxDisabled returns whether or not relaying of transactions for the given
// peer is disabled.
// It is safe for concurrent access.
func (sp *serverPeer) relayTxDisabled() bool {
	sp.relayMtx.Lock()
	isDisabled := sp.disableRelayTx
	sp.relayMtx.Unlock()

	return isDisabled
}

// addressesToSend removes known and repeated endpoints before sampling.
// Legacy addr cannot carry Tor v3. BIP155 retires Tor v2 in both formats.
func (sp *serverPeer) addressesToSend(addresses []*wire.NetAddressV2, v2 bool) []*wire.NetAddressV2 {
	seen := make(map[string]struct{}, len(addresses))
	addrs := make([]*wire.NetAddressV2, 0, len(addresses))
	sp.addressesMtx.RLock()
	defer sp.addressesMtx.RUnlock()
	for _, addr := range addresses {
		key := addrmgr.NetAddressKey(addr)
		if key == "" || addr.IsTorV2() || (!v2 && addr.IsTorV3()) {
			continue
		}
		if _, ok := seen[key]; ok || sp.knownAddresses.Contains(key) {
			continue
		}
		seen[key] = struct{}{}
		addrs = append(addrs, addr)
	}
	return addrs
}

// pushAddrMsg marks only the addresses selected for the outgoing message.
func (sp *serverPeer) pushAddrMsg(addresses []*wire.NetAddressV2) {
	v2 := sp.WantsAddrV2()
	addrs := sp.addressesToSend(addresses, v2)
	if len(addrs) == 0 {
		return
	}

	if v2 {
		known, err := sp.PushAddrV2Msg(addrs)
		if err != nil {
			peerLog.Errorf("Can't push addrv2 message to %s: %v", sp.Peer, err)
			sp.Disconnect()
			return
		}
		sp.addKnownAddresses(known)
		return
	}

	legacy := make([]*wire.NetAddress, 0, len(addrs))
	for _, addr := range addrs {
		legacy = append(legacy, addr.ToLegacy())
	}
	known, err := sp.PushAddrMsg(legacy)
	if err != nil {
		peerLog.Errorf("Can't push address message to %s: %v", sp.Peer, err)
		sp.Disconnect()
		return
	}

	addrs = addrs[:0]
	for _, addr := range known {
		addrs = append(addrs, wire.NetAddressV2FromBytes(
			addr.Timestamp, addr.Services, addr.IP, addr.Port,
		))
	}
	sp.addKnownAddresses(addrs)
}

// addBanScore increases the persistent and decaying ban score fields by the
// values passed as parameters. If the resulting score exceeds half of the ban
// threshold, a warning is logged including the reason provided. Further, if
// the score is above the ban threshold, the peer will be banned and
// disconnected.
func (sp *serverPeer) addBanScore(persistent, transient uint32, reason string) bool {
	// No warning is logged and no score is calculated if banning is disabled.
	if cfg.DisableBanning {
		return false
	}
	if sp.isWhitelisted {
		peerLog.Debugf("Misbehaving whitelisted peer %s: %s", sp, reason)
		return false
	}

	warnThreshold := cfg.BanThreshold >> 1
	if transient == 0 && persistent == 0 {
		// The score is not being increased, but a warning message is still
		// logged if the score is above the warn threshold.
		score := sp.banScore.Int()
		if score > warnThreshold {
			peerLog.Warnf("Misbehaving peer %s: %s -- ban score is %d, "+
				"it was not increased this time", sp, reason, score)
		}
		return false
	}
	score := sp.banScore.Increase(persistent, transient)
	if score > warnThreshold {
		peerLog.Warnf("Misbehaving peer %s: %s -- ban score increased to %d",
			sp, reason, score)
		if score > cfg.BanThreshold {
			peerLog.Warnf("Misbehaving peer %s -- banning and disconnecting",
				sp)
			sp.server.BanPeer(sp)
			sp.Disconnect()
			return true
		}
	}
	return false
}

// hasServices returns whether or not the provided advertised service flags have
// all of the provided desired service flags set.
func hasServices(advertised, desired wire.ServiceFlag) bool {
	return advertised&desired == desired
}

// ShouldReconnectV1 is invoked when we need to determine if we are going to
// reconnect to an outbound peer. This will return true if we attempted to
// connect to the peer using the v2 transport, and need to fall back to v1.
func (sp *serverPeer) ShouldReconnectV1() bool {
	return sp.ShouldDowngradeToV1()
}

// OnVersion is invoked when a peer receives a version bitcoin message
// and is used to negotiate the protocol version details as well as kick start
// the communications.
func (sp *serverPeer) OnVersion(_ *peer.Peer, msg *wire.MsgVersion) *wire.MsgReject {
	// Update the address manager with the advertised services for outbound
	// connections in case they have changed.  This is not done for inbound
	// connections to help prevent malicious behavior and is skipped when
	// running on the simulation test network since it is only intended to
	// connect to specified peers and actively avoids advertising and
	// connecting to discovered peers.
	//
	// NOTE: This is done before rejecting peers that are too old to ensure
	// it is updated regardless in the case a new minimum protocol version is
	// enforced and the remote node has not upgraded yet.
	isInbound := sp.Inbound()
	remoteAddr := sp.NA()
	addrManager := sp.server.addrManager
	if !cfg.SimNet && !isInbound {
		addrManager.SetServices(remoteAddr, msg.Services)
	}

	// Ignore peers that have a protocol version that is too old.  The peer
	// negotiation logic will disconnect it after this callback returns.
	if msg.ProtocolVersion < int32(peer.MinAcceptableProtocolVersion) {
		return nil
	}

	// Reject outbound peers that are not full nodes.
	wantServices := wire.SFNodeNetwork
	if !isInbound && !hasServices(msg.Services, wantServices) {
		missingServices := wantServices & ^msg.Services
		srvrLog.Debugf("Rejecting peer %s with services %v due to not "+
			"providing desired services %v", sp.Peer, msg.Services,
			missingServices)
		reason := fmt.Sprintf("required services %#x not offered",
			uint64(missingServices))
		return wire.NewMsgReject(msg.Command(), wire.RejectNonstandard, reason)
	}

	if !cfg.SimNet && !isInbound {
		// After soft-fork activation, only make outbound
		// connection to peers if they flag that they're segwit
		// enabled.
		chain := sp.server.chain
		segwitActive, err := chain.IsDeploymentActive(chaincfg.DeploymentSegwit)
		if err != nil {
			peerLog.Errorf("Unable to query for segwit soft-fork state: %v",
				err)
			return nil
		}

		if segwitActive && !sp.IsWitnessEnabled() {
			peerLog.Infof("Disconnecting non-segwit peer %v, isn't segwit "+
				"enabled and we need more segwit enabled peers", sp)
			sp.Disconnect()
			return nil
		}
	}

	// Add the remote peer time as a sample for creating an offset against
	// the local clock to keep the network time in sync.
	sp.server.timeSource.AddTimeSample(sp.Addr(), msg.Timestamp)

	// Choose whether or not to relay transactions before a filter command
	// is received.
	sp.setDisableRelayTx(msg.DisableRelayTx)

	return nil
}

// OnVerAck is invoked when a peer receives a verack bitcoin message and is used
// to kick start communication with them.
func (sp *serverPeer) OnVerAck(_ *peer.Peer, _ *wire.MsgVerAck) {
	sp.server.AddPeer(sp)

	// A buffered handoff is not an admission decision. Rejected peers
	// are disconnected and shutdown may abandon the handoff entirely.
	select {
	case <-sp.admitted:
	case <-sp.DisconnectNotify():
	case <-sp.server.quit:
	}
}

// txRelayFilters holds the fee minimum and the active bloom filter for
// one inventory response. The filter itself still tracks matching outputs.
type txRelayFilters struct {
	minFee int64
	filter *bloom.Filter
}

func (sp *serverPeer) txFilters() txRelayFilters {
	f := txRelayFilters{minFee: atomic.LoadInt64(&sp.feeFilter)}
	if sp.filter.IsLoaded() {
		f.filter = sp.filter
	}
	return f
}

// Apply the fee threshold before a bloom match can update the filter.
// Announced and requested transaction inventories use the same criteria.
// Explicit getdata requests do not.
func (f txRelayFilters) matches(desc *mempool.TxDesc) bool {
	if f.minFee > 0 && desc.FeePerKB < f.minFee {
		return false
	}
	return f.filter == nil || f.filter.MatchTxAndUpdate(desc.Tx)
}

// OnMemPool is invoked when a peer receives a mempool bitcoin message.
// It creates and sends an inventory message with the contents of the memory
// pool up to the maximum allowed per message,
// subject to the peer's fee and bloom filters.
func (sp *serverPeer) OnMemPool(_ *peer.Peer, msg *wire.MsgMemPool) {
	// Only allow mempool requests if the server has bloom filtering
	// enabled.
	if sp.server.services&wire.SFNodeBloom != wire.SFNodeBloom {
		peerLog.Debugf("peer %v sent mempool request with bloom "+
			"filtering disabled -- disconnecting", sp)
		sp.Disconnect()
		return
	}

	// A decaying ban score increase is applied to prevent flooding.
	// The ban score accumulates and passes the ban threshold if a burst of
	// mempool messages comes from a peer. The score decays each minute to
	// half of its value.
	if sp.addBanScore(0, 33, "mempool") {
		return
	}

	invMsg := sp.mempoolInventory(sp.server.txMemPool.TxDescs())
	if len(invMsg.InvList) > 0 {
		sp.QueueMessage(invMsg, nil)
	}
}

// inventoryWindow allocates the wire pointers and their values together
// in two arrays. Both arrays live exactly as long as this response.
func inventoryWindow(kind wire.InvType, count int) *wire.MsgInv {
	items := make([]wire.InvVect, min(count, wire.MaxInvPerMsg))
	inv := &wire.MsgInv{InvList: make([]*wire.InvVect, len(items))}
	for i := range items {
		items[i].Type = kind
		inv.InvList[i] = &items[i]
	}
	return inv
}

// mempoolInventory owns the private slice returned by TxDescs. Compact
// matches in place before allocating the response. A bloom match can update
// the peer filter, so visit each entry only once and stop at the send limit.
func (sp *serverPeer) mempoolInventory(txDescs []*mempool.TxDesc) *wire.MsgInv {
	// Filter commands are processed serially with this request. A peer
	// with no filters can use the snapshot directly.
	matches := txDescs
	filters := sp.txFilters()
	if filters.minFee > 0 || filters.filter != nil {
		matches = txDescs[:0]
		for _, desc := range txDescs {
			if !filters.matches(desc) {
				continue
			}
			matches = append(matches, desc)
			if len(matches) == wire.MaxInvPerMsg {
				break
			}
		}
	}
	inv := inventoryWindow(wire.InvTypeTx, len(matches))
	for i, iv := range inv.InvList {
		iv.Hash = *matches[i].Tx.Hash()
	}
	return inv
}

// OnTx waits for the sync manager to finish processing a peer's transaction.
func (sp *serverPeer) OnTx(_ *peer.Peer, msg *wire.MsgTx) {
	if cfg.BlocksOnly {
		peerLog.Tracef("Ignoring tx %v from %v - blocksonly enabled",
			msg.TxHash(), sp)
		return
	}

	// Add the transaction to the known inventory for the peer.
	// Convert the raw MsgTx to a btcutil.Tx which provides some convenience
	// methods and things such as hash caching.
	tx := btcutil.NewTx(msg)
	iv := wire.NewInvVect(wire.InvTypeTx, tx.Hash())
	sp.AddKnownInventory(iv)

	// Queue the transaction up to be handled by the sync manager and
	// intentionally block further receives until the transaction is fully
	// processed and known good or bad.  This helps prevent a malicious peer
	// from queuing up a bunch of bad transactions before disconnecting (or
	// being disconnected) and wasting memory.
	sp.server.syncManager.QueueTx(tx, sp.Peer, sp.txProcessed)
	<-sp.txProcessed
}

// OnBlock is invoked when a peer receives a block bitcoin message.  It
// blocks until the bitcoin block has been fully processed.
func (sp *serverPeer) OnBlock(_ *peer.Peer, msg *wire.MsgBlock, buf []byte) {
	// Convert the raw MsgBlock to a btcutil.Block which provides some
	// convenience methods and things such as hash caching.
	block := btcutil.NewBlockFromBlockAndBytes(msg, buf)

	// Add the block to the known inventory for the peer.
	iv := wire.NewInvVect(wire.InvTypeBlock, block.Hash())
	sp.AddKnownInventory(iv)

	// Queue the block up to be handled by the block
	// manager and intentionally block further receives
	// until the bitcoin block is fully processed and known
	// good or bad.  This helps prevent a malicious peer
	// from queuing up a bunch of bad blocks before
	// disconnecting (or being disconnected) and wasting
	// memory.  Additionally, this behavior is depended on
	// by at least the block acceptance test tool as the
	// reference implementation processes blocks in the same
	// thread and therefore blocks further messages until
	// the bitcoin block has been fully processed.
	sp.server.syncManager.QueueBlock(block, sp.Peer, sp.blockProcessed)
	<-sp.blockProcessed
}

// OnInv is invoked when a peer receives an inv bitcoin message and is
// used to examine the inventory being advertised by the remote peer and react
// accordingly.  We pass the message down to blockmanager which will call
// QueueMessage with any appropriate responses.
func (sp *serverPeer) OnInv(_ *peer.Peer, msg *wire.MsgInv) {
	if !cfg.BlocksOnly {
		if len(msg.InvList) > 0 {
			sp.server.syncManager.QueueInv(msg, sp.Peer)
		}
		return
	}

	newInv := wire.NewMsgInvSizeHint(uint(len(msg.InvList)))
	for _, invVect := range msg.InvList {
		if invVect.Type&^wire.InvWitnessFlag == wire.InvTypeTx {
			peerLog.Tracef("Ignoring tx %v in inv from %v -- "+
				"blocksonly enabled", invVect.Hash, sp)
			if sp.ProtocolVersion() >= wire.BIP0037Version {
				peerLog.Infof("Peer %v is announcing "+
					"transactions -- disconnecting", sp)
				sp.Disconnect()
				return
			}
			continue
		}
		err := newInv.AddInvVect(invVect)
		if err != nil {
			peerLog.Errorf("Failed to add inventory vector: %v", err)
			break
		}
	}

	if len(newInv.InvList) > 0 {
		sp.server.syncManager.QueueInv(newInv, sp.Peer)
	}
}

// OnHeaders is invoked when a peer receives a headers bitcoin
// message.  The message is passed down to the sync manager.
func (sp *serverPeer) OnHeaders(_ *peer.Peer, msg *wire.MsgHeaders) {
	sp.server.syncManager.QueueHeaders(msg, sp.Peer)
}

// OnGetData is invoked when a peer receives a getdata bitcoin message and is
// used to deliver block and transaction information.
func (sp *serverPeer) OnGetData(_ *peer.Peer, msg *wire.MsgGetData) {
	length := len(msg.InvList)
	if length == 0 {
		return
	}

	// A decaying ban score increase is applied to prevent exhausting
	// resources with unusually large inventory queries.
	//
	// Requesting more than the maximum inventory vector length within a
	// short period of time yields a score above the default ban threshold.
	// Sustained bursts of small requests are not penalized as that would
	// potentially ban peers performing IBD.
	//
	// This incremental score decays each minute to half of its value.
	if sp.addBanScore(0, uint32(length)*99/wire.MaxInvPerMsg, "getdata") {
		return
	}

	// Each request completes exactly once, including lookup failures
	// and filtered blocks with no response. A single buffered channel has
	// room for every outstanding completion even if shutdown ends the wait.
	const window = 5
	done := make(chan struct{}, window)
	disconnected := sp.DisconnectNotify()
	pending := 0
	wait := func() bool {
		for pending > 0 {
			// A synchronous lookup failure or filtered request
			// already completed before we entered the wait.
			select {
			case <-done:
				pending--
				continue
			default:
			}

			select {
			case <-done:
				pending--
			case <-disconnected:
				return false
			case <-sp.quit:
				return false
			case <-sp.server.quit:
				return false
			}
		}
		return true
	}

	stopped := func() bool {
		return interruptRequested(disconnected) || interruptRequested(sp.quit) ||
			interruptRequested(sp.server.quit)
	}
	var failed *wire.MsgNotFound
	for _, iv := range msg.InvList {
		// Avoid opening more database transactions for a closed peer.
		if stopped() {
			return
		}
		if err := sp.server.pushInventory(sp, iv, done); err != nil {
			if failed == nil {
				failed = &wire.MsgNotFound{}
			}
			if err := failed.AddInvVect(iv); err != nil {
				peerLog.Warnf("Cannot build notfound response: %v", err)
				return
			}
		}
		pending++
		if pending == window && !wait() {
			return
		}
	}

	// A partial window always has room for the final notfound reply.
	if failed != nil && !stopped() {
		sp.QueueMessage(failed, done)
		pending++
	}
	wait()
}

// pushInventory sends the requested inventory to the given peer.
func (s *server) pushInventory(sp *serverPeer, iv *wire.InvVect,
	doneChan chan<- struct{}) error {

	switch iv.Type {
	case wire.InvTypeWitnessTx:
		return s.pushTxMsg(sp, &iv.Hash, doneChan, wire.WitnessEncoding)

	case wire.InvTypeTx:
		return s.pushTxMsg(sp, &iv.Hash, doneChan, wire.BaseEncoding)

	case wire.InvTypeWitnessBlock:
		return s.pushBlockMsg(
			sp, &iv.Hash, doneChan, wire.WitnessEncoding,
		)

	case wire.InvTypeBlock:
		return s.pushBlockMsg(sp, &iv.Hash, doneChan, wire.BaseEncoding)

	case wire.InvTypeFilteredWitnessBlock:
		return s.pushMerkleBlockMsg(
			sp, &iv.Hash, doneChan, wire.WitnessEncoding,
		)

	case wire.InvTypeFilteredBlock:
		return s.pushMerkleBlockMsg(
			sp, &iv.Hash, doneChan, wire.BaseEncoding,
		)

	default:
		peerLog.Warnf("Unknown type in inventory request %d", iv.Type)

		if doneChan != nil {
			doneChan <- struct{}{}
		}

		return errors.New("unknown inventory type")
	}
}

// OnGetBlocks is invoked when a peer receives a getblocks bitcoin
// message.
func (sp *serverPeer) OnGetBlocks(_ *peer.Peer, msg *wire.MsgGetBlocks) {
	// Each locator replaces the previous continuation, even if the
	// new request finds no blocks. Look ahead by one to distinguish an
	// exact stop or tip from a response that needs a follow-up request.
	sp.continueHash = nil
	hashes := sp.server.chain.LocateBlocks(msg.BlockLocatorHashes, &msg.HashStop,
		wire.MaxBlocksPerMsg+1)
	if len(hashes) == 0 {
		return
	}
	if len(hashes) > wire.MaxBlocksPerMsg {
		hashes = hashes[:wire.MaxBlocksPerMsg]
		last := hashes[len(hashes)-1]
		sp.continueHash = &last
	}
	sp.QueueMessage(blockInventory(hashes), nil)
}

func blockInventory(hashes []chainhash.Hash) *wire.MsgInv {
	inv := inventoryWindow(wire.InvTypeBlock, len(hashes))
	for i, iv := range inv.InvList {
		iv.Hash = hashes[i]
	}
	return inv
}

// OnGetHeaders is invoked when a peer receives a getheaders bitcoin
// message.
func (sp *serverPeer) OnGetHeaders(_ *peer.Peer, msg *wire.MsgGetHeaders) {
	// Ignore getheaders requests if not in sync.
	if !sp.server.syncManager.IsCurrent() {
		return
	}

	// Find the most recent known block in the best chain based on the block
	// locator and fetch all of the headers after it until either
	// wire.MaxBlockHeadersPerMsg have been fetched or the provided stop
	// hash is encountered.
	//
	// Use the block after the genesis block if no other blocks in the
	// provided locator are known.  This does mean the client will start
	// over with the genesis block if unknown block locators are provided.
	//
	// This mirrors the behavior in the reference implementation.
	chain := sp.server.chain
	headers := chain.LocateHeaders(msg.BlockLocatorHashes, &msg.HashStop)

	// Send found headers to the requesting peer.
	blockHeaders := make([]*wire.BlockHeader, len(headers))
	for i := range headers {
		blockHeaders[i] = &headers[i]
	}
	sp.QueueMessage(&wire.MsgHeaders{Headers: blockHeaders}, nil)
}

// The compact filter index follows the active chain only. A node may
// serve blocks without maintaining this optional index.
func (s *server) canServeFilters(filterType wire.FilterType, stop *chainhash.Hash) bool {
	return s.cfIndex != nil && filterType == wire.GCSFilterRegular &&
		s.syncManager.IsCurrent() && s.chain.MainChainHasBlock(stop)
}

func filterBlockHashes(hashes []chainhash.Hash) []*chainhash.Hash {
	ptrs := make([]*chainhash.Hash, len(hashes))
	for i := range hashes {
		ptrs[i] = &hashes[i]
	}
	return ptrs
}

// OnGetCFilters serves a complete range of committed filters.
func (sp *serverPeer) OnGetCFilters(_ *peer.Peer, msg *wire.MsgGetCFilters) {
	s := sp.server
	if !s.canServeFilters(msg.FilterType, &msg.StopHash) {
		return
	}
	hashes, err := s.chain.HeightToHashRange(int32(msg.StartHeight), &msg.StopHash, wire.MaxGetCFiltersReqRange)
	if err != nil {
		peerLog.Debugf("Invalid getcfilters request: %v", err)
		return
	}
	filters, err := s.cfIndex.FiltersByBlockHashes(filterBlockHashes(hashes), msg.FilterType)
	if err != nil {
		peerLog.Errorf("Error retrieving cfilters: %v", err)
		return
	}
	// A missing entry must not leave the peer with only a prefix.
	for i, data := range filters {
		if len(data) == 0 || len(data) > wire.MaxCFilterDataSize {
			peerLog.Warnf("Invalid or missing cfilter for %v", hashes[i])
			return
		}
	}
	if !s.chain.MainChainHasBlock(&msg.StopHash) {
		return
	}
	for i, data := range filters {
		sp.QueueMessage(wire.NewMsgCFilter(msg.FilterType, &hashes[i], data), nil)
	}
}

// OnGetCFHeaders serves the filter hashes and preceding filter header.
func (sp *serverPeer) OnGetCFHeaders(_ *peer.Peer, msg *wire.MsgGetCFHeaders) {
	s := sp.server
	if msg.StartHeight > math.MaxInt32 || !s.canServeFilters(msg.FilterType, &msg.StopHash) {
		return
	}
	start := int32(msg.StartHeight)
	limit := wire.MaxCFHeadersPerMsg
	if start > 0 {
		// Include the predecessor in the same ancestry lookup.
		start--
		limit++
	}
	hashes, err := s.chain.HeightToHashRange(start, &msg.StopHash, limit)
	if err != nil {
		peerLog.Debugf("Invalid getcfheaders request: %v", err)
		return
	}
	reply := wire.NewMsgCFHeaders()
	reply.FilterType = msg.FilterType
	reply.StopHash = msg.StopHash
	if msg.StartHeight > 0 {
		if len(hashes) < 2 {
			return
		}
		raw, err := s.cfIndex.FilterHeaderByBlockHash(&hashes[0], msg.FilterType)
		if err != nil {
			peerLog.Errorf("Error retrieving CF header: %v", err)
			return
		}
		if err := reply.PrevFilterHeader.SetBytes(raw); err != nil {
			peerLog.Warnf("Invalid or missing CF header for %v", hashes[0])
			return
		}
		hashes = hashes[1:]
	}
	raw, err := s.cfIndex.FilterHashesByBlockHashes(filterBlockHashes(hashes), msg.FilterType)
	if err != nil {
		peerLog.Errorf("Error retrieving cfilter hashes: %v", err)
		return
	}
	for i, data := range raw {
		hash, err := chainhash.NewHash(data)
		if err != nil {
			peerLog.Warnf("Invalid or missing CF hash for %v", hashes[i])
			return
		}
		if err := reply.AddCFHash(hash); err != nil {
			peerLog.Warnf("Unable to append CF hash: %v", err)
			return
		}
	}
	if s.chain.MainChainHasBlock(&msg.StopHash) {
		sp.QueueMessage(reply, nil)
	}
}

// filterCheckpoints returns an immutable snapshot. Message serialization
// can continue after QueueMessage returns, so a later extension or reorg
// must never modify any previously published backing array.
func (s *server) filterCheckpoints(kind wire.FilterType, hashes []chainhash.Hash) ([]cfHeaderKV, error) {
	s.cfCheckptCachesMtx.RLock()
	cached := s.cfCheckptCaches[kind]
	s.cfCheckptCachesMtx.RUnlock()

	// Matching block hashes imply identical ancestry through that point.
	common := min(len(cached), len(hashes))
	for common > 0 && cached[common-1].blockHash != hashes[common-1] {
		common--
	}
	if common == len(hashes) {
		return cached[:common], nil
	}

	missing := filterBlockHashes(hashes[common:])
	headers, err := s.cfIndex.FilterHeadersByBlockHashes(missing, kind)
	if err != nil {
		return nil, err
	}
	entries := make([]cfHeaderKV, len(hashes))
	copy(entries, cached[:common])
	for i, raw := range headers {
		entry := &entries[common+i]
		entry.blockHash = *missing[i]
		if err := entry.filterHeader.SetBytes(raw); err != nil {
			return nil, fmt.Errorf("invalid or missing CF header for %v: %w", entry.blockHash, err)
		}
	}

	// A concurrent request might already have cached a longer prefix
	// of this same branch. Retain it when the two snapshots agree.
	last := len(entries) - 1
	s.cfCheckptCachesMtx.Lock()
	current := s.cfCheckptCaches[kind]
	if len(current) <= len(entries) || current[last].blockHash != entries[last].blockHash {
		s.cfCheckptCaches[kind] = entries
	}
	s.cfCheckptCachesMtx.Unlock()
	return entries, nil
}

// OnGetCFCheckpt serves filter headers at each checkpoint interval.
func (sp *serverPeer) OnGetCFCheckpt(_ *peer.Peer, msg *wire.MsgGetCFCheckpt) {
	s := sp.server
	if !s.canServeFilters(msg.FilterType, &msg.StopHash) {
		return
	}
	hashes, err := s.chain.IntervalBlockHashes(&msg.StopHash, wire.CFCheckptInterval)
	if err != nil {
		peerLog.Debugf("Invalid getcfcheckpt request: %v", err)
		return
	}
	entries, err := s.filterCheckpoints(msg.FilterType, hashes)
	if err != nil {
		peerLog.Errorf("Error retrieving cfilter headers: %v", err)
		return
	}
	if !s.chain.MainChainHasBlock(&msg.StopHash) {
		return
	}
	reply := wire.NewMsgCFCheckpt(msg.FilterType, &msg.StopHash, len(entries))
	for i := range entries {
		if err := reply.AddCFHeader(&entries[i].filterHeader); err != nil {
			peerLog.Warnf("Unable to append CF checkpoint: %v", err)
			return
		}
	}
	sp.QueueMessage(reply, nil)
}

// enforceNodeBloomFlag disconnects the peer if the server is not configured to
// allow bloom filters.  Additionally, if the peer has negotiated to a protocol
// version  that is high enough to observe the bloom filter service support bit,
// it will be banned since it is intentionally violating the protocol.
func (sp *serverPeer) enforceNodeBloomFlag(cmd string) bool {
	if sp.server.services&wire.SFNodeBloom != wire.SFNodeBloom {
		// Ban the peer if the protocol version is high enough that the
		// peer is knowingly violating the protocol and banning is
		// enabled.
		//
		// NOTE: Even though the addBanScore function already examines
		// whether or not banning is enabled, it is checked here as well
		// to ensure the violation is logged and the peer is
		// disconnected regardless.
		if sp.ProtocolVersion() >= wire.BIP0111Version &&
			!cfg.DisableBanning {

			// Disconnect the peer regardless of whether it was
			// banned.
			sp.addBanScore(100, 0, cmd)
			sp.Disconnect()
			return false
		}

		// Disconnect the peer regardless of protocol version or banning
		// state.
		peerLog.Debugf("%s sent an unsupported %s request -- "+
			"disconnecting", sp, cmd)
		sp.Disconnect()
		return false
	}

	return true
}

// OnFeeFilter is invoked when a peer receives a feefilter bitcoin message and
// is used by remote peers to request that no transactions which have a fee rate
// lower than provided value are inventoried to them.  The peer will be
// disconnected if an invalid fee filter value is provided.
func (sp *serverPeer) OnFeeFilter(_ *peer.Peer, msg *wire.MsgFeeFilter) {
	// Check that the passed minimum fee is a valid amount.
	if msg.MinFee < 0 || msg.MinFee > btcutil.MaxSatoshi {
		peerLog.Debugf("Peer %v sent an invalid feefilter '%v' -- "+
			"disconnecting", sp, btcutil.Amount(msg.MinFee))
		sp.Disconnect()
		return
	}

	atomic.StoreInt64(&sp.feeFilter, msg.MinFee)
}

// OnFilterAdd is invoked when a peer receives a filteradd bitcoin
// message and is used by remote peers to add data to an already loaded bloom
// filter.  The peer will be disconnected if a filter is not loaded when this
// message is received or the server is not configured to allow bloom filters.
func (sp *serverPeer) OnFilterAdd(_ *peer.Peer, msg *wire.MsgFilterAdd) {
	// Disconnect and/or ban depending on the node bloom services flag and
	// negotiated protocol version.
	if !sp.enforceNodeBloomFlag(msg.Command()) {
		return
	}

	if !sp.filter.IsLoaded() {
		peerLog.Debugf("%s sent a filteradd request with no filter "+
			"loaded -- disconnecting", sp)
		sp.Disconnect()
		return
	}

	sp.filter.Add(msg.Data)
}

// OnFilterClear is invoked when a peer receives a filterclear bitcoin
// message and is used by remote peers to clear an already loaded bloom filter.
// The peer will be disconnected if a filter is not loaded when this message is
// received  or the server is not configured to allow bloom filters.
func (sp *serverPeer) OnFilterClear(_ *peer.Peer, msg *wire.MsgFilterClear) {
	// Disconnect and/or ban depending on the node bloom services flag and
	// negotiated protocol version.
	if !sp.enforceNodeBloomFlag(msg.Command()) {
		return
	}

	if !sp.filter.IsLoaded() {
		peerLog.Debugf("%s sent a filterclear request with no "+
			"filter loaded -- disconnecting", sp)
		sp.Disconnect()
		return
	}

	sp.filter.Unload()
}

// OnFilterLoad is invoked when a peer receives a filterload bitcoin
// message. The loaded filter is used for
// delivering merkle blocks and associated transactions that match the filter.
// The peer will be disconnected if the server is not configured to allow bloom
// filters.
func (sp *serverPeer) OnFilterLoad(_ *peer.Peer, msg *wire.MsgFilterLoad) {
	// Disconnect and/or ban depending on the node bloom services flag and
	// negotiated protocol version.
	if !sp.enforceNodeBloomFlag(msg.Command()) {
		return
	}

	// Install the filter before enabling relay. An announcement that
	// observes enabled relay must already be subject to this filter.
	sp.filter.Reload(msg)
	sp.setDisableRelayTx(false)
}

// OnGetAddr is invoked when a peer receives a getaddr bitcoin message
// and is used to provide the peer with known addresses from the address
// manager.
func (sp *serverPeer) OnGetAddr(_ *peer.Peer, msg *wire.MsgGetAddr) {
	// Don't return any addresses when running on the simulation test
	// network.  This helps prevent the network from becoming another
	// public test network since it will not be able to learn about other
	// peers that have not specifically been provided.
	if cfg.SimNet {
		return
	}

	// Do not accept getaddr requests from outbound peers.  This reduces
	// fingerprinting attacks.
	if !sp.Inbound() {
		peerLog.Debugf("Ignoring getaddr request from outbound peer "+
			"%v", sp)
		return
	}

	// Only allow one getaddr request per connection to discourage
	// address stamping of inv announcements.
	if sp.sentAddrs {
		peerLog.Debugf("Ignoring repeated getaddr request from peer "+
			"%v", sp)
		return
	}
	sp.sentAddrs = true

	// Get the current known addresses from the address manager.
	addrCache := sp.server.addrManager.AddressCache()

	// Push the addresses.
	sp.pushAddrMsg(addrCache)
}

// OnAddr is invoked when a peer receives an addr bitcoin message and is
// used to notify the server about advertised addresses.
func (sp *serverPeer) OnAddr(_ *peer.Peer, msg *wire.MsgAddr) {
	// Ignore addresses when running on the simulation test network.  This
	// helps prevent the network from becoming another public test network
	// since it will not be able to learn about other peers that have not
	// specifically been provided.
	if cfg.SimNet {
		return
	}

	// Ignore old style addresses which don't include a timestamp.
	if sp.ProtocolVersion() < wire.NetAddressTimeVersion {
		return
	}

	// A message that has no addresses is invalid.
	if len(msg.AddrList) == 0 {
		peerLog.Errorf("Command [%s] from %s does not contain any addresses",
			msg.Command(), sp.Peer)
		sp.Disconnect()
		return
	}

	addrs := make([]*wire.NetAddressV2, 0, len(msg.AddrList))
	for _, na := range msg.AddrList {
		if !sp.Connected() {
			return
		}
		if na == nil {
			continue
		}
		addrs = append(addrs, wire.NetAddressV2FromBytes(
			na.Timestamp, na.Services, na.IP, na.Port,
		))
	}
	sp.recordAddresses(addrs, time.Now())
}

// OnAddrV2 is invoked when a peer receives an addrv2 bitcoin message and is
// used to notify the server about advertised addresses.
func (sp *serverPeer) OnAddrV2(_ *peer.Peer, msg *wire.MsgAddrV2) {
	// Ignore if simnet for the same reasons as the regular addr message.
	if cfg.SimNet {
		return
	}

	// An empty AddrV2 message is invalid.
	if len(msg.AddrList) == 0 {
		peerLog.Errorf("Command [%s] from %s does not contain any "+
			"addresses", msg.Command(), sp.Peer)
		sp.Disconnect()
		return
	}

	sp.recordAddresses(msg.AddrList, time.Now())
}

// recordAddresses applies the same timestamp and address policy to both
// formats without modifying the decoded announcement.
func (sp *serverPeer) recordAddresses(received []*wire.NetAddressV2, now time.Time) {
	cutoff := now.Add(10 * time.Minute)
	addrs := make([]*wire.NetAddressV2, 0, len(received))
	for _, na := range received {
		if !sp.Connected() {
			return
		}
		if na == nil || na.Addr == nil || na.IsTorV2() {
			continue
		}
		if na.Timestamp.After(cutoff) {
			corrected := *na
			corrected.Timestamp = now.Add(-5 * 24 * time.Hour)
			na = &corrected
		}
		addrs = append(addrs, na)
	}
	if len(addrs) > 0 {
		sp.addKnownAddresses(addrs)
		sp.server.addrManager.AddAddresses(addrs, sp.NA())
	}
}

// OnRead is invoked when a peer receives a message and it is used to update
// the bytes received by the server.
func (sp *serverPeer) OnRead(_ *peer.Peer, bytesRead int, msg wire.Message, err error) {
	sp.server.AddBytesReceived(uint64(bytesRead))
}

// OnWrite is invoked when a peer sends a message and it is used to update
// the bytes sent by the server.
func (sp *serverPeer) OnWrite(_ *peer.Peer, bytesWritten int, msg wire.Message, err error) {
	sp.server.AddBytesSent(uint64(bytesWritten))
}

// OnNotFound is invoked when a peer sends a notfound message.
func (sp *serverPeer) OnNotFound(p *peer.Peer, msg *wire.MsgNotFound) {
	if !sp.Connected() {
		return
	}

	var numBlocks, numTxns uint32
	for _, inv := range msg.InvList {
		switch inv.Type {
		case wire.InvTypeBlock:
			numBlocks++
		case wire.InvTypeWitnessBlock:
			numBlocks++
		case wire.InvTypeTx:
			numTxns++
		case wire.InvTypeWitnessTx:
			numTxns++
		default:
			peerLog.Debugf("Invalid inv type '%d' in notfound message from %s",
				inv.Type, sp)
			sp.Disconnect()
			return
		}
	}
	if numBlocks > 0 {
		blockStr := pickNoun(uint64(numBlocks), "block", "blocks")
		reason := fmt.Sprintf("%d %v not found", numBlocks, blockStr)
		if sp.addBanScore(20*numBlocks, 0, reason) {
			return
		}
	}
	if numTxns > 0 {
		txStr := pickNoun(uint64(numTxns), "transaction", "transactions")
		reason := fmt.Sprintf("%d %v not found", numTxns, txStr)
		if sp.addBanScore(0, 10*numTxns, reason) {
			return
		}
	}

	sp.server.syncManager.QueueNotFound(msg, p)
}

const firstRebroadcastDelay = 5 * time.Minute

// rebroadcastDelay schedules the next attempt in 1 to 1800 seconds.
// A failed read must not reset the timer to zero in a tight loop.
func rebroadcastDelay(r io.Reader) time.Duration {
	seconds, err := rand.Int(r, big.NewInt(1800))
	if err != nil {
		srvrLog.Warnf("Unable to choose rebroadcast interval: %v", err)
		return firstRebroadcastDelay
	}
	return (1 + time.Duration(seconds.Int64())) * time.Second
}

// AddRebroadcastInventory adds 'iv' to the list of inventories to be
// rebroadcasted at random intervals until they show up in a block.
func (s *server) AddRebroadcastInventory(iv *wire.InvVect, data interface{}) {
	// Ignore empty keys and requests during shutdown.
	if iv == nil || atomic.LoadInt32(&s.shutdown) != 0 {
		return
	}

	select {
	case s.modifyRebroadcastInv <- broadcastInventoryAdd{invVect: *iv, data: data}:
	case <-s.quit:
	}
}

// RemoveRebroadcastInventory removes 'iv' from the list of items to be
// rebroadcasted if present.
func (s *server) RemoveRebroadcastInventory(iv *wire.InvVect) {
	// Ignore empty keys and requests during shutdown.
	if iv == nil || atomic.LoadInt32(&s.shutdown) != 0 {
		return
	}

	select {
	case s.modifyRebroadcastInv <- broadcastInventoryDel(*iv):
	case <-s.quit:
	}
}

// relayTransactions generates and relays inventory vectors for all of the
// passed transactions to all connected peers.
func (s *server) relayTransactions(txns []*mempool.TxDesc) {
	for _, txD := range txns {
		iv := wire.NewInvVect(wire.InvTypeTx, txD.Tx.Hash())
		s.RelayInventory(iv, txD)
	}
}

// AnnounceNewTransactions generates and relays inventory vectors and notifies
// both websocket and getblocktemplate long poll clients of the passed
// transactions.  This function should be called whenever new transactions
// are added to the mempool.
func (s *server) AnnounceNewTransactions(txns []*mempool.TxDesc) {
	// Generate and relay inventory vectors for all newly accepted
	// transactions.
	s.relayTransactions(txns)

	// Notify both websocket and getblocktemplate long poll clients of all
	// newly accepted transactions.
	if s.rpcServer != nil {
		s.rpcServer.NotifyNewTransactions(txns)
	}
}

// Transaction has one confirmation on the main chain. Now we can mark it as no
// longer needing rebroadcasting.
func (s *server) TransactionConfirmed(tx *btcutil.Tx) {
	// Rebroadcasting is only necessary when the RPC server is active.
	if s.rpcServer == nil {
		return
	}

	iv := wire.NewInvVect(wire.InvTypeTx, tx.Hash())
	s.RemoveRebroadcastInventory(iv)
}

// pushTxMsg sends a tx message for the provided transaction hash to the
// connected peer.  An error is returned if the transaction hash is not known.
func (s *server) pushTxMsg(sp *serverPeer, hash *chainhash.Hash,
	doneChan chan<- struct{}, encoding wire.MessageEncoding) error {

	// Attempt to fetch the requested transaction from the pool.  A
	// call could be made to check for existence first, but simply trying
	// to fetch a missing transaction results in the same behavior.
	tx, err := s.txMemPool.FetchTransaction(hash)
	if err != nil {
		peerLog.Tracef("Unable to fetch tx %v from transaction "+
			"pool: %v", hash, err)

		if doneChan != nil {
			doneChan <- struct{}{}
		}
		return err
	}

	sp.QueueMessageWithEncoding(tx.MsgTx(), doneChan, encoding)

	return nil
}

// pushBlockMsg sends a block message for the provided block hash to the
// connected peer.  An error is returned if the block hash is not known.
func (s *server) pushBlockMsg(sp *serverPeer, hash *chainhash.Hash,
	doneChan chan<- struct{}, encoding wire.MessageEncoding) error {

	// Decode before the database can reclaim the serialized block.
	var msgBlock wire.MsgBlock
	err := sp.server.db.View(func(dbTx database.Tx) error {
		blockBytes, err := dbTx.FetchBlock(hash)
		if err != nil {
			return err
		}
		return msgBlock.Deserialize(bytes.NewReader(blockBytes))
	})
	if err != nil {
		peerLog.Tracef("Unable to read requested block hash "+
			"%v: %v", hash, err)

		if doneChan != nil {
			doneChan <- struct{}{}
		}
		return err
	}

	// We only send the channel for this message if we aren't sending
	// an inv straight after.
	var dc chan<- struct{}
	continueHash := sp.continueHash
	sendInv := continueHash != nil && continueHash.IsEqual(hash)
	if !sendInv {
		dc = doneChan
	}
	sp.QueueMessageWithEncoding(&msgBlock, dc, encoding)

	// When the peer requests the final block that was advertised in
	// response to a getblocks message which requested more blocks than
	// would fit into a single message, send it a new inventory message
	// to trigger it to issue another getblocks message for the next
	// batch of inventory.
	if sendInv {
		best := sp.server.chain.BestSnapshot()
		sp.QueueMessage(blockInventory([]chainhash.Hash{best.Hash}), doneChan)
		sp.continueHash = nil
	}
	return nil
}

// pushMerkleBlockMsg sends a merkleblock message for the provided block hash to
// the connected peer.  Since a merkle block requires the peer to have a filter
// loaded, this call will simply be ignored if there is no filter loaded.  An
// error is returned if the block hash is not known.
func (s *server) pushMerkleBlockMsg(sp *serverPeer, hash *chainhash.Hash,
	doneChan chan<- struct{}, encoding wire.MessageEncoding) error {

	// Do not send a response if the peer doesn't have a filter loaded.
	if !sp.filter.IsLoaded() {
		if doneChan != nil {
			doneChan <- struct{}{}
		}
		return nil
	}

	// Fetch the raw block bytes from the database.
	blk, err := sp.server.chain.BlockByHash(hash)
	if err != nil {
		peerLog.Tracef("Unable to fetch requested block hash %v: %v",
			hash, err)

		if doneChan != nil {
			doneChan <- struct{}{}
		}
		return err
	}

	// Generate a merkle block by filtering the requested block according
	// to the filter for the peer.
	merkle, matchedTxIndices := bloom.NewMerkleBlock(blk, sp.filter)

	// Send the merkleblock.  Only send the done channel with this message
	// if no transactions will be sent afterwards.
	var dc chan<- struct{}
	if len(matchedTxIndices) == 0 {
		dc = doneChan
	}
	sp.QueueMessage(merkle, dc)

	// Finally, send any matched transactions.
	blkTransactions := blk.MsgBlock().Transactions
	for i, txIndex := range matchedTxIndices {
		// Only send the done channel on the final transaction.
		var dc chan<- struct{}
		if i == len(matchedTxIndices)-1 {
			dc = doneChan
		}
		if txIndex < uint32(len(blkTransactions)) {
			sp.QueueMessageWithEncoding(blkTransactions[txIndex], dc,
				encoding)
		}
	}

	return nil
}

// handleUpdatePeerHeight updates the heights of all peers who were known to
// announce a block we recently accepted.
func (s *server) handleUpdatePeerHeights(state *peerState, umsg updatePeerHeightsMsg) {
	state.forAllPeers(func(sp *serverPeer) {
		// The origin peer should already have the updated height.
		if sp.Peer == umsg.originPeer {
			return
		}

		// The sync manager may already have recorded a newer block.
		sp.ConfirmAnnouncedBlock(umsg.newHash, umsg.newHeight)
	})
}

// handleAddPeerMsg deals with adding new peers.  It is invoked from the
// peerHandler goroutine.
func (s *server) handleAddPeerMsg(state *peerState, sp *serverPeer) bool {
	if sp == nil || !sp.Connected() {
		return false
	}

	if sp.syncRegistered {
		return true
	}

	// A handshake may finish after an operator removed and even
	// re-added the same address. Only the current request may join.
	if sp.persistent {
		if _, ok := s.persistentRequests[sp.connReq]; !ok {
			sp.Disconnect()
			return false
		}
	}

	// Disconnect peers with unwanted user agents.
	if sp.HasUndesiredUserAgent(s.agentBlacklist, s.agentWhitelist) {
		sp.Disconnect()
		return false
	}

	// Ignore new peers if we're shutting down.
	if atomic.LoadInt32(&s.shutdown) != 0 {
		srvrLog.Infof("New peer %s ignored - server is shutting down", sp)
		sp.Disconnect()
		return false
	}

	// Disconnect banned peers.
	host, _, err := net.SplitHostPort(sp.Addr())
	if err != nil {
		srvrLog.Debugf("can't split hostport %v", err)
		sp.Disconnect()
		return false
	}
	if banEnd, ok := state.banned[host]; ok {
		if time.Now().Before(banEnd) {
			srvrLog.Debugf("Peer %s is banned for another %v - disconnecting",
				host, time.Until(banEnd))
			sp.Disconnect()
			return false
		}

		srvrLog.Infof("Peer %s is no longer banned", host)
		delete(state.banned, host)
	}

	// TODO: Check for max peers from a single IP.

	// Limit max number of total peers.
	if state.Count() >= cfg.MaxPeers {
		srvrLog.Infof("Max peers reached [%d] - disconnecting peer %s",
			cfg.MaxPeers, sp)
		sp.Disconnect()
		// TODO: how to handle permanent peers here?
		// they should be rescheduled.
		return false
	}

	// Add the new peer and start it.
	srvrLog.Debugf("New peer %s", sp)
	if sp.Inbound() {
		state.inboundPeers[sp.ID()] = sp
	} else {
		state.outboundGroups[addrmgr.GroupKey(sp.NA())]++
		if sp.persistent {
			state.persistentPeers[sp.ID()] = sp
		} else {
			state.outboundPeers[sp.ID()] = sp
		}
	}

	// Update the address' last seen time if the peer has acknowledged
	// our version and has sent us its version as well.
	if sp.VerAckReceived() && sp.VersionKnown() && sp.NA() != nil {
		s.addrManager.Connected(sp.NA())
	}

	// Signal the sync manager this peer is a new sync candidate.
	s.syncManager.NewPeer(sp.Peer)
	sp.syncRegistered = true
	close(sp.admitted)

	// Update the address manager and request known addresses from the
	// remote peer for outbound connections. This is skipped when running on
	// the simulation test network since it is only intended to connect to
	// specified peers and actively avoids advertising and connecting to
	// discovered peers.
	if !cfg.SimNet && !sp.Inbound() {
		// Advertise the local address when the server accepts incoming
		// connections and it believes itself to be close to the best
		// known tip.
		if !cfg.DisableListen && s.syncManager.IsCurrent() {
			// Get address that best matches.
			lna := s.addrManager.GetBestLocalAddress(sp.NA())
			if addrmgr.IsRoutable(lna) {
				// Filter addresses the peer already knows about.
				addresses := []*wire.NetAddressV2{lna}
				sp.pushAddrMsg(addresses)
			}
		}

		// Request known addresses if the server address manager needs
		// more and the peer has a protocol version new enough to
		// include a timestamp with addresses.
		hasTimestamp := sp.ProtocolVersion() >= wire.NetAddressTimeVersion
		if s.addrManager.NeedMoreAddresses() && hasTimestamp {
			sp.QueueMessage(wire.NewMsgGetAddr(), nil)
		}

		// Mark the address as a known good address.
		s.addrManager.Good(sp.NA())
	}

	return true
}

// handleDonePeerMsg deals with peers that have signalled they are done.  It is
// invoked from the peerHandler goroutine.
func (s *server) handleDonePeerMsg(state *peerState, sp *serverPeer) {
	// An RPC disconnect can remove the map entry first. Conversely,
	// rejected handshakes have verack but were never sync candidates.
	if sp.syncRegistered {
		sp.syncRegistered = false
		s.syncManager.DonePeer(sp.Peer)
	}

	var list map[int32]*serverPeer
	if sp.persistent {
		list = state.persistentPeers
	} else if sp.Inbound() {
		list = state.inboundPeers
	} else {
		list = state.outboundPeers
	}

	// Regardless of whether the peer was found in our list, we'll inform
	// our connection manager about the disconnection. This can happen if we
	// process a peer's `done` message before its `add`.
	if !sp.Inbound() {
		switch {
		case sp.persistent:
			// Explicit removal has already retired the request. Only
			// an ordinary loss should schedule a reconnect.
			if _, ok := s.persistentRequests[sp.connReq]; ok {
				s.connManager.Disconnect(sp.connReq.ID())
			}

		// If this isn't a persistent peer, but we failed a v2
		// handshake, then we'll disconnect, but trigger a reconnect so
		// we can use v1 instead.
		case sp.ShouldReconnectV1():
			s.connManager.Disconnect(
				sp.connReq.ID(), connmgr.WithTriggerReconnect(),
			)

		default:
			s.connManager.Remove(sp.connReq.ID())
			go s.connManager.NewConnReq()
		}
	}

	if id := sp.ID(); list[id] == sp {
		if !sp.Inbound() {
			state.releaseOutboundGroup(sp)
		}
		delete(list, id)
		srvrLog.Debugf("Removed peer %s", sp)
	}
}

// handleBanPeerMsg deals with banning peers.  It is invoked from the
// peerHandler goroutine.
func (s *server) handleBanPeerMsg(state *peerState, sp *serverPeer) {
	host, _, err := net.SplitHostPort(sp.Addr())
	if err != nil {
		srvrLog.Debugf("can't split ban peer %s %v", sp.Addr(), err)
		return
	}
	direction := directionString(sp.Inbound())
	srvrLog.Infof("Banned peer %s (%s) for %v", host, direction,
		cfg.BanDuration)
	state.banned[host] = time.Now().Add(cfg.BanDuration)
}

// handleRelayInvMsg deals with relaying inventory to peers that are not already
// known to have it.  It is invoked from the peerHandler goroutine.
func (s *server) handleRelayInvMsg(state *peerState, msg relayMsg) {
	state.forAllPeers(func(sp *serverPeer) {
		if !sp.Connected() {
			return
		}

		// If the inventory is a block and the peer prefers headers,
		// generate and send a headers message instead of an inventory
		// message.
		if msg.invVect.Type == wire.InvTypeBlock && sp.WantsHeaders() {
			blockHeader, ok := msg.data.(wire.BlockHeader)
			if !ok {
				peerLog.Warnf("Underlying data for headers" +
					" is not a block header")
				return
			}
			msgHeaders := wire.NewMsgHeaders()
			if err := msgHeaders.AddBlockHeader(&blockHeader); err != nil {
				peerLog.Errorf("Failed to add block"+
					" header: %v", err)
				return
			}
			sp.QueueMessage(msgHeaders, nil)
			return
		}

		if msg.invVect.Type == wire.InvTypeTx {
			// Don't relay the transaction to the peer when it has
			// transaction relaying disabled.
			if sp.relayTxDisabled() {
				return
			}

			txD, ok := msg.data.(*mempool.TxDesc)
			if !ok {
				peerLog.Warnf("Underlying data for tx inv "+
					"relay is not a *mempool.TxDesc: %T",
					msg.data)
				return
			}

			if !sp.txFilters().matches(txD) {
				return
			}
		}

		// Queue the inventory to be relayed with the next batch.
		// It will be ignored if the peer is already known to
		// have the inventory.
		sp.QueueInventory(&msg.invVect)
	})
}

// handleBroadcastMsg deals with broadcasting messages to peers.  It is invoked
// from the peerHandler goroutine.
func (s *server) handleBroadcastMsg(state *peerState, bmsg *broadcastMsg) {
	state.forAllPeers(func(sp *serverPeer) {
		if !sp.Connected() {
			return
		}

		for _, ep := range bmsg.excludePeers {
			if sp == ep {
				return
			}
		}

		sp.QueueMessage(bmsg.message, nil)
	})
}

type getConnCountMsg struct {
	reply chan int32
}

type getPeersMsg struct {
	reply chan []*serverPeer
}

type getOutboundGroup struct {
	key   string
	reply chan int
}

// persistentPeerInfo is a snapshot of a configured outbound target,
// including targets waiting for their first dial or a retry.
type persistentPeerInfo struct {
	address   string
	resolved  string
	connected bool
}

type getAddedNodesMsg struct {
	reply chan []persistentPeerInfo
}

type disconnectNodeMsg struct {
	cmp   func(*serverPeer) bool
	reply chan error
}

type connectNodeMsg struct {
	addr      string
	dst       net.Addr
	permanent bool
	reply     chan error
}

type removeNodeMsg struct {
	id    int32
	addr  string
	reply chan error
}

func (s *server) persistentRequest(addr string) *connmgr.ConnReq {
	for req, name := range s.persistentRequests {
		if addr == name || addr == req.Addr.String() {
			return req
		}
	}
	return nil
}

// connectOutbound records the original target before starting the dial.
// RPCs can list or remove it immediately, including by its configured name.
func (s *server) connectOutbound(addr string, dst net.Addr, permanent bool) {
	req := &connmgr.ConnReq{Addr: dst, Permanent: permanent}
	if permanent {
		if s.persistentRequests == nil {
			s.persistentRequests = make(map[*connmgr.ConnReq]string)
		}
		s.persistentRequests[req] = addr
	}
	s.connManager.ConnectAsync(req)
}

// submitPeerQuery hands a query to the peer handler or stops waiting when
// the server exits. The channel is unbuffered and only the active handler
// receives from it, so a successful send always has exactly one reply.
func (s *server) submitPeerQuery(msg interface{}) error {
	select {
	case s.query <- msg:
		return nil
	case <-s.quit:
		return errors.New("peer handler is shutting down")
	}
}

// handleQuery is the central handler for all queries and commands from other
// goroutines related to peer state.
func (s *server) handleQuery(state *peerState, querymsg interface{}) {
	switch msg := querymsg.(type) {
	case getConnCountMsg:
		nconnected := int32(0)
		state.forAllPeers(func(sp *serverPeer) {
			if sp.Connected() {
				nconnected++
			}
		})
		msg.reply <- nconnected

	case getPeersMsg:
		peers := make([]*serverPeer, 0, state.Count())
		state.forAllPeers(func(sp *serverPeer) {
			if !sp.Connected() {
				return
			}
			peers = append(peers, sp)
		})
		msg.reply <- peers

	case connectNodeMsg:
		// TODO: duplicate oneshots?
		// Limit max number of total peers.
		if state.Count() >= cfg.MaxPeers {
			msg.reply <- errors.New("max peers reached")
			return
		}
		if s.persistentRequest(msg.addr) != nil || s.persistentRequest(msg.dst.String()) != nil {
			if msg.permanent {
				msg.reply <- errors.New("peer already added")
			} else {
				msg.reply <- errors.New("peer exists as a permanent peer")
			}
			return
		}
		s.connectOutbound(msg.addr, msg.dst, msg.permanent)
		msg.reply <- nil

	case removeNodeMsg:
		var req *connmgr.ConnReq
		if msg.addr != "" {
			req = s.persistentRequest(msg.addr)
		} else if sp := state.persistentPeers[msg.id]; sp != nil {
			req = sp.connReq
		}
		if req == nil {
			msg.reply <- errors.New("peer not found")
			return
		}
		delete(s.persistentRequests, req)
		s.connManager.RemoveRequest(req)
		disconnectPeer(state.persistentPeers, func(sp *serverPeer) bool {
			return sp.connReq == req
		}, state.releaseOutboundGroup)
		msg.reply <- nil

	case getOutboundGroup:
		msg.reply <- state.outboundGroups[msg.key]

	// Request a list of the persistent (added) peers.
	case getAddedNodesMsg:
		online := make(map[*connmgr.ConnReq]bool, len(state.persistentPeers))
		for _, sp := range state.persistentPeers {
			online[sp.connReq] = sp.Connected()
		}
		targets := make([]persistentPeerInfo, 0, len(s.persistentRequests))
		for req, addr := range s.persistentRequests {
			targets = append(targets, persistentPeerInfo{
				address: addr, resolved: req.Addr.String(), connected: online[req],
			})
		}
		sort.Slice(targets, func(i, j int) bool { return targets[i].address < targets[j].address })
		msg.reply <- targets

	case disconnectNodeMsg:
		// Check inbound peers. We pass a nil callback since we don't
		// require any additional actions on disconnect for inbound peers.
		found := disconnectPeer(state.inboundPeers, msg.cmp, nil)
		if found {
			msg.reply <- nil
			return
		}

		// Disconnect every matching outbound peer in a single pass.
		// Later done notifications will find them absent from the map.
		for id, sp := range state.outboundPeers {
			if msg.cmp(sp) {
				found = true
				state.releaseOutboundGroup(sp)
				delete(state.outboundPeers, id)
				sp.Disconnect()
			}
		}
		if found {
			msg.reply <- nil
			return
		}

		msg.reply <- errors.New("peer not found")
	}
}

// disconnectPeer attempts to drop the connection of a targeted peer in the
// passed peer list. Targets are identified via usage of the passed
// `compareFunc`, which should return `true` if the passed peer is the target
// peer. This function returns true on success and false if the peer is unable
// to be located. If the peer is found, and the passed callback: `whenFound'
// isn't nil, we call it with the peer as the argument before it is removed
// from the peerList, and is disconnected from the server.
func disconnectPeer(peerList map[int32]*serverPeer, compareFunc func(*serverPeer) bool, whenFound func(*serverPeer)) bool {
	for addr, peer := range peerList {
		if compareFunc(peer) {
			if whenFound != nil {
				whenFound(peer)
			}

			// This is ok because we are not continuing
			// to iterate so won't corrupt the loop.
			delete(peerList, addr)
			peer.Disconnect()
			return true
		}
	}
	return false
}

// newPeerConfig returns the configuration for the given serverPeer.
func newPeerConfig(sp *serverPeer) *peer.Config {
	return &peer.Config{
		Listeners: peer.MessageListeners{
			OnVersion:      sp.OnVersion,
			OnVerAck:       sp.OnVerAck,
			OnMemPool:      sp.OnMemPool,
			OnTx:           sp.OnTx,
			OnBlock:        sp.OnBlock,
			OnInv:          sp.OnInv,
			OnHeaders:      sp.OnHeaders,
			OnGetData:      sp.OnGetData,
			OnGetBlocks:    sp.OnGetBlocks,
			OnGetHeaders:   sp.OnGetHeaders,
			OnGetCFilters:  sp.OnGetCFilters,
			OnGetCFHeaders: sp.OnGetCFHeaders,
			OnGetCFCheckpt: sp.OnGetCFCheckpt,
			OnFeeFilter:    sp.OnFeeFilter,
			OnFilterAdd:    sp.OnFilterAdd,
			OnFilterClear:  sp.OnFilterClear,
			OnFilterLoad:   sp.OnFilterLoad,
			OnGetAddr:      sp.OnGetAddr,
			OnAddr:         sp.OnAddr,
			OnAddrV2:       sp.OnAddrV2,
			OnRead:         sp.OnRead,
			OnWrite:        sp.OnWrite,
			OnNotFound:     sp.OnNotFound,
		},
		NewestBlock:         sp.newestBlock,
		HostToNetAddress:    sp.server.addrManager.HostToNetAddress,
		Proxy:               cfg.Proxy,
		UserAgentName:       userAgentName,
		UserAgentVersion:    userAgentVersion,
		UserAgentComments:   cfg.UserAgentComments,
		ChainParams:         sp.server.chainParams,
		Services:            sp.server.services,
		DisableRelayTx:      cfg.BlocksOnly,
		ProtocolVersion:     peer.MaxProtocolVersion,
		TrickleInterval:     cfg.TrickleInterval,
		DisableStallHandler: cfg.DisableStallHandler,
		UsingV2Conn:         cfg.V2Transport,
	}
}

// beginPeer registers a socket handoff before shutdown can wait for peers.
// An accept or dial callback may arrive after the manager itself has stopped.
func (s *server) beginPeer(conn net.Conn) bool {
	s.lifecycleMu.Lock()
	accepted := atomic.LoadInt32(&s.shutdown) == 0
	if accepted {
		s.wg.Add(1)
	}
	s.lifecycleMu.Unlock()

	if !accepted {
		if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			srvrLog.Debugf("Closing late peer connection: %v", err)
		}
	}
	return accepted
}

// associatePeer keeps the handoff registered until disconnect cleanup has
// finished, including peers that never reach the active maps.
func (s *server) associatePeer(sp *serverPeer, conn net.Conn) {
	sp.AssociateConnection(conn)
	go func() {
		defer s.wg.Done()
		s.peerDoneHandler(sp)
	}()
}

// inboundPeerConnected is invoked by the connection manager when a new inbound
// connection is established.  It initializes a new inbound server peer
// instance, associates it with the connection, and starts a goroutine to wait
// for disconnection.
func (s *server) inboundPeerConnected(conn net.Conn) {
	if !s.beginPeer(conn) {
		return
	}
	sp := newServerPeer(s, false)
	sp.isWhitelisted = isWhitelisted(conn.RemoteAddr())
	sp.Peer = peer.NewInboundPeer(newPeerConfig(sp))
	s.associatePeer(sp, conn)
}

// outboundPeerConnected is invoked by the connection manager when a new
// outbound connection is established.  It initializes a new outbound server
// peer instance, associates it with the relevant state such as the connection
// request instance and the connection itself, and finally notifies the address
// manager of the attempt.
func (s *server) outboundPeerConnected(c *connmgr.ConnReq, conn net.Conn) {
	if !s.beginPeer(conn) {
		return
	}
	peerAddr := c.Addr.String()
	sp := newServerPeer(s, c.Permanent)

	peerCfg := newPeerConfig(sp)

	// Check with the P2PDowngrader if this connection attempt should be
	// forced to v1.
	if s.p2pDowngrader.ShouldDowngrade(peerAddr) {
		srvrLog.Infof("Forcing V1 connection to %s as requested by "+
			"P2P downgrader.", peerAddr)

		peerCfg.UsingV2Conn = false
	}

	p, err := peer.NewOutboundPeer(peerCfg, peerAddr)
	if err != nil {
		defer s.wg.Done()
		srvrLog.Debugf("Cannot create outbound peer %s: %v",
			c.Addr, err)

		if c.Permanent {
			s.connManager.Disconnect(c.ID())
		} else {
			s.connManager.Remove(c.ID())
			go s.connManager.NewConnReq()
		}
		return
	}

	sp.Peer = p
	sp.connReq = c
	sp.isWhitelisted = isWhitelisted(conn.RemoteAddr())
	s.associatePeer(sp, conn)
}

// peerDoneHandler closes pending handshakes at shutdown and notifies the
// server of disconnection. Disconnect can also be in progress elsewhere.
func (s *server) peerDoneHandler(sp *serverPeer) {
	select {
	case <-sp.DisconnectNotify():
	case <-s.quit:
		sp.Disconnect()
		sp.WaitForDisconnect()
	}

	// If this is an outbound peer and the shouldDowngradeToV1 bool is set
	// on the underlying Peer, trigger a reconnect using the OG v1
	// connection scheme.
	if !sp.Inbound() && sp.ShouldDowngradeToV1() {
		srvrLog.Infof("Peer %s indicated v2->v1 downgrade. "+
			"Marking for next attempt as v1.", sp.Addr())

		s.p2pDowngrader.MarkForDowngrade(sp.Addr())
	}

	// This is sent to a buffered channel, so it may not execute immediately.
	select {
	case s.donePeers <- sp:
	case <-s.quit:
	}

	close(sp.quit)
}

// peerHandler is used to handle peer operations such as adding and removing
// peers to and from the server, banning peers, and broadcasting messages to
// peers.  It must be run in a goroutine.
func (s *server) peerHandler() {
	// Load known addresses before processing any peer callbacks.
	s.addrManager.Start()

	srvrLog.Tracef("Starting peer handler")

	state := &peerState{
		inboundPeers:    make(map[int32]*serverPeer),
		persistentPeers: make(map[int32]*serverPeer),
		outboundPeers:   make(map[int32]*serverPeer),
		banned:          make(map[string]time.Time),
		outboundGroups:  make(map[string]int),
	}

	if !cfg.DisableDNSSeed {
		// Add peers discovered through DNS to the address manager.
		connmgr.SeedFromDNS(activeNetParams.Params, defaultRequiredServices,
			btcdLookup, func(addrs []*wire.NetAddressV2) {
				// Bitcoind uses a lookup of the dns seeder here. This
				// is rather strange since the values looked up by the
				// DNS seed lookups will vary quite a lot.
				// to replicate this behaviour we put all addresses as
				// having come from the first one.
				s.addrManager.AddAddresses(addrs, addrs[0])
			})
	}
	// Register the handlers before shutdown can wait for them.
	s.connManager.Start()
	banCleanup := time.NewTicker(time.Minute)
	defer banCleanup.Stop()

out:
	for {
		select {
		// New peers connected to the server.
		case p := <-s.newPeers:
			s.handleAddPeerMsg(state, p)

		// Disconnected peers.
		case p := <-s.donePeers:
			s.handleDonePeerMsg(state, p)

		// Block accepted in mainchain or orphan, update peer height.
		case umsg := <-s.peerHeightsUpdate:
			s.handleUpdatePeerHeights(state, umsg)

		// Peer to ban.
		case p := <-s.banPeers:
			s.handleBanPeerMsg(state, p)

		case now := <-banCleanup.C:
			state.expireBans(now)

		// New inventory to potentially be relayed to other peers.
		case invMsg := <-s.relayInv:
			s.handleRelayInvMsg(state, invMsg)

		// Message to broadcast to all connected peers except those
		// which are excluded by the message.
		case bmsg := <-s.broadcast:
			s.handleBroadcastMsg(state, &bmsg)

		case qmsg := <-s.query:
			s.handleQuery(state, qmsg)

		case <-s.quit:
			// Disconnect all peers on server shutdown.
			state.forAllPeers(func(sp *serverPeer) {
				srvrLog.Tracef("Shutdown peer %s", sp)
				sp.Disconnect()
			})
			break out
		}
	}

	s.connManager.Stop()
	s.connManager.Wait()
	if err := s.addrManager.Stop(); err != nil {
		s.peerStopErr = fmt.Errorf("save peer addresses: %w", err)
	}

	// Handshakes that completed before the shutdown signal may still
	// own a socket in the queue, outside the active peer maps.
cleanup:
	for {
		select {
		case p := <-s.newPeers:
			p.Disconnect()
		default:
			break cleanup
		}
	}
	s.wg.Done()
	srvrLog.Tracef("Peer handler done")
}

// AddPeer adds a new peer that has already been connected to the server.
func (s *server) AddPeer(sp *serverPeer) {
	if sp == nil {
		return
	}
	select {
	case s.newPeers <- sp:
		// A buffered send can still succeed after the final drain.
		if atomic.LoadInt32(&s.shutdown) == 0 {
			return
		}
	case <-s.quit:
	}
	sp.Disconnect()
}

// BanPeer bans a peer that has already been connected to the server by ip.
func (s *server) BanPeer(sp *serverPeer) {
	select {
	case s.banPeers <- sp:
	case <-s.quit:
	}
}

// RelayInventory relays the passed inventory vector to all connected peers
// that are not already known to have it.
func (s *server) RelayInventory(invVect *wire.InvVect, data interface{}) {
	if invVect == nil || atomic.LoadInt32(&s.shutdown) != 0 {
		return
	}
	select {
	case s.relayInv <- relayMsg{invVect: *invVect, data: data}:
	case <-s.quit:
	}
}

// BroadcastMessage sends msg to all peers currently connected to the server
// except the excluded peers. The caller may reuse the exclusion slice, but
// the shared message must remain immutable.
func (s *server) BroadcastMessage(msg wire.Message, exclPeers ...*serverPeer) {
	if atomic.LoadInt32(&s.shutdown) != 0 {
		return
	}

	// XXX: Need to determine if this is an alert that has already been
	// broadcast and refrain from broadcasting again.
	bmsg := broadcastMsg{message: msg, excludePeers: slices.Clone(exclPeers)}
	select {
	case s.broadcast <- bmsg:
	case <-s.quit:
	}
}

// ConnectedCount returns the number of currently connected peers.
func (s *server) ConnectedCount() int32 {
	replyChan := make(chan int32)

	if err := s.submitPeerQuery(getConnCountMsg{reply: replyChan}); err != nil {
		return 0
	}

	return <-replyChan
}

// OutboundGroupCount returns the number of peers connected to the given
// outbound group key.
func (s *server) OutboundGroupCount(key string) int {
	replyChan := make(chan int)
	if err := s.submitPeerQuery(getOutboundGroup{key: key, reply: replyChan}); err != nil {
		return 0
	}
	return <-replyChan
}

// AddBytesSent adds the passed number of bytes to the total bytes sent counter
// for the server.  It is safe for concurrent access.
func (s *server) AddBytesSent(bytesSent uint64) {
	atomic.AddUint64(&s.bytesSent, bytesSent)
}

// AddBytesReceived adds the passed number of bytes to the total bytes received
// counter for the server.  It is safe for concurrent access.
func (s *server) AddBytesReceived(bytesReceived uint64) {
	atomic.AddUint64(&s.bytesReceived, bytesReceived)
}

// NetTotals returns the sum of all bytes received and sent across the network
// for all peers.  It is safe for concurrent access.
func (s *server) NetTotals() (uint64, uint64) {
	return atomic.LoadUint64(&s.bytesReceived),
		atomic.LoadUint64(&s.bytesSent)
}

// UpdatePeerHeights updates the heights of all peers who have have announced
// the latest connected main chain block, or a recognized orphan. These height
// updates allow us to dynamically refresh peer heights, ensuring sync peer
// selection has access to the latest block heights for each peer.
func (s *server) UpdatePeerHeights(latestBlkHash *chainhash.Hash, latestHeight int32, updateSource *peer.Peer) {
	if latestBlkHash == nil || atomic.LoadInt32(&s.shutdown) != 0 {
		return
	}
	select {
	case s.peerHeightsUpdate <- updatePeerHeightsMsg{
		newHash:    *latestBlkHash,
		newHeight:  latestHeight,
		originPeer: updateSource,
	}:
	case <-s.quit:
	}
}

// rebroadcastHandler keeps track of user submitted inventories that we have
// sent out but have not yet made it into a block. We periodically rebroadcast
// them in case our peers restarted or otherwise lost track of them.
func (s *server) rebroadcastHandler() {
	defer s.wg.Done()
	timer := time.NewTimer(firstRebroadcastDelay)
	defer timer.Stop()
	s.rebroadcast(timer.C, func() {
		timer.Reset(rebroadcastDelay(rand.Reader))
	})
}

// Schedule each round after the previous round finishes. A slow relay
// should not cause the next timer to fire during the current batch.
func (s *server) rebroadcast(ticks <-chan time.Time, schedule func()) {
	pending := make(map[wire.InvVect]interface{})
	var batch []wire.InvVect
	for !interruptRequested(s.quit) {
		// Enable a send only for an item still pending in this round.
		// Keep accepting confirmations while the relay queue is full.
		var send chan<- relayMsg
		var next relayMsg
		if len(batch) != 0 {
			iv := batch[0]
			data, ok := pending[iv]
			// A confirmation can precede an RPC add, and evictions do
			// not send confirmations. Only relay transactions we have.
			if ok && iv.Type&^wire.InvWitnessFlag == wire.InvTypeTx &&
				!s.txMemPool.IsTransactionInPool(&iv.Hash) {
				delete(pending, iv)
				ok = false
			}
			if !ok {
				batch = batch[1:]
				continue
			}
			send = s.relayInv
			next = relayMsg{invVect: iv, data: data}
		} else if batch != nil {
			batch = nil
			schedule()
		}

		select {
		case riv := <-s.modifyRebroadcastInv:
			switch msg := riv.(type) {
			case broadcastInventoryAdd:
				pending[msg.invVect] = msg.data
			case broadcastInventoryDel:
				delete(pending, wire.InvVect(msg))
			}

		case <-ticks:
			// Snapshot just the keys. New submissions join the next
			// round, and deleted entries release their payloads now.
			batch = make([]wire.InvVect, 0, len(pending))
			for iv := range pending {
				batch = append(batch, iv)
			}

		case send <- next:
			batch = batch[1:]

		case <-s.quit:
			return
		}
	}
}

// Start begins accepting connections from peers.
func (s *server) Start() {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	if atomic.LoadInt32(&s.shutdown) != 0 || !atomic.CompareAndSwapInt32(&s.started, 0, 1) {
		return
	}

	srvrLog.Trace("Starting server")

	// Server startup time. Used for the uptime command for uptime calculation.
	s.startupTime = time.Now().Unix()

	// Manage sync independently. The peer handler can block on a
	// paused or full sync queue and must not own its shutdown.
	s.syncManager.Start()
	s.wg.Add(1)
	go s.peerHandler()

	if s.nat != nil {
		s.wg.Add(1)
		go s.upnpUpdateThread()
	}

	if s.rpcServer != nil {
		s.wg.Add(2)
		go func() {
			defer s.wg.Done()
			select {
			case <-s.quit:
				return
			case <-s.rpcServer.RequestedProcessShutdown():
			}
			select {
			case <-s.quit:
			case shutdownRequestChannel <- struct{}{}:
			}
		}()

		// Start the rebroadcastHandler, which ensures user tx received by
		// the RPC server are rebroadcast until being included in a block.
		go s.rebroadcastHandler()

		s.rpcServer.cfg.StartupTime = s.startupTime
		s.rpcServer.Start()
	}

	// Start the CPU miner if generation is enabled.
	if cfg.Generate {
		s.cpuMiner.Start()
	}
}

// Stop gracefully shuts down the server by stopping and disconnecting all
// peers and the main listener. Repeated calls return the original result.
func (s *server) Stop() error {
	// No new workers can register after this transition. Release the
	// lock before waiting on I/O so late handoffs can close promptly.
	s.lifecycleMu.Lock()
	first := atomic.CompareAndSwapInt32(&s.shutdown, 0, 1)
	s.lifecycleMu.Unlock()
	if !first {
		<-s.shutdownDone
		return s.shutdownErr
	}

	defer close(s.shutdownDone)
	srvrLog.Warnf("Server shutting down")

	close(s.quit)
	var stopErr error
	if s.rpcServer != nil {
		stopErr = s.rpcServer.stopAccepting()
	}

	// Release queued peer notifications and mining requests before
	// waiting for either of their producers.
	if err := s.syncManager.Stop(); err != nil {
		stopErr = errors.Join(stopErr, fmt.Errorf("stop sync manager: %w", err))
	}
	if s.rpcServer != nil {
		stopErr = errors.Join(stopErr, s.rpcServer.waitForRequests())
	}
	s.cpuMiner.Stop()
	if atomic.LoadInt32(&s.started) == 0 {
		// No peer handler is running to release the bound listeners.
		s.connManager.Stop()
	}
	// Take the estimator snapshot after the last update, outside
	// the database transaction.
	s.wg.Wait()
	stopErr = errors.Join(stopErr, s.peerStopErr, s.mappingStopErr)
	state := s.feeEstimator.Save()
	err := s.db.Update(func(tx database.Tx) error {
		return tx.Metadata().Put(mempool.EstimateFeeDatabaseKey, state)
	})
	if err != nil {
		stopErr = errors.Join(stopErr, fmt.Errorf("save fee estimator: %w", err))
	}
	s.shutdownErr = stopErr
	return stopErr
}

// WaitForShutdown waits for the handlers and the final database update,
// including when a scheduled shutdown is running in another goroutine.
func (s *server) WaitForShutdown() {
	<-s.shutdownDone
}

// ScheduleShutdown schedules the first requested deadline. Stopping the
// server cancels any remaining warnings and prevents new timers.
func (s *server) ScheduleShutdown(duration time.Duration) {
	deadline := time.Now().Add(duration)
	s.lifecycleMu.Lock()
	if s.shutdownSched || atomic.LoadInt32(&s.shutdown) != 0 {
		s.lifecycleMu.Unlock()
		return
	}
	s.shutdownSched = true
	s.wg.Add(1)
	s.lifecycleMu.Unlock()

	srvrLog.Warnf("Server shutdown in %v", duration)
	go func() {
		expired := s.waitForShutdownDeadline(deadline)
		// Stop waits on the worker group, including the timer above.
		s.wg.Done()
		if expired {
			if err := s.Stop(); err != nil {
				srvrLog.Errorf("Scheduled shutdown: %v", err)
			}
		}
	}()
}

// waitForShutdownDeadline reports whether the deadline expired before
// cancellation. Recompute the time left after each wakeup so a delayed
// warning cannot move the deadline or report missed intervals as time left.
func (s *server) waitForShutdownDeadline(deadline time.Time) bool {
	remaining := time.Until(deadline)
	timer := time.NewTimer(min(remaining, dynamicTickDuration(remaining)))
	defer timer.Stop()
	for {
		select {
		case <-s.quit:
			return false
		case <-timer.C:
			remaining = time.Until(deadline)
			if remaining <= 0 {
				return true
			}
			timer.Reset(min(remaining, dynamicTickDuration(remaining)))
			if remaining >= time.Second {
				srvrLog.Warnf("Server shutdown in %v", remaining.Round(time.Second))
			}
		}
	}
}

// parseListeners determines whether each listen address is IPv4 and IPv6 and
// returns a slice of appropriate net.Addrs to listen on with TCP. It also
// properly detects addresses which apply to "all interfaces" and adds the
// address as both IPv4 and IPv6.
func parseListeners(addrs []string) ([]net.Addr, error) {
	netAddrs := make([]net.Addr, 0, len(addrs)*2)
	for _, addr := range addrs {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			// Shouldn't happen due to already being normalized.
			return nil, err
		}

		// Empty host or host of * on plan9 is both IPv4 and IPv6.
		if host == "" || (host == "*" && runtime.GOOS == "plan9") {
			netAddrs = append(netAddrs, simpleAddr{net: "tcp4", addr: addr})
			netAddrs = append(netAddrs, simpleAddr{net: "tcp6", addr: addr})
			continue
		}

		// Strip IPv6 zone id if present since net.ParseIP does not
		// handle it.
		zoneIndex := strings.LastIndex(host, "%")
		if zoneIndex > 0 {
			host = host[:zoneIndex]
		}

		// Parse the IP.
		ip := net.ParseIP(host)
		if ip == nil {
			return nil, fmt.Errorf("'%s' is not a valid IP address", host)
		}

		// To4 returns nil when the IP is not an IPv4 address, so use
		// this determine the address type.
		if ip.To4() == nil {
			netAddrs = append(netAddrs, simpleAddr{net: "tcp6", addr: addr})
		} else {
			netAddrs = append(netAddrs, simpleAddr{net: "tcp4", addr: addr})
		}
	}
	return netAddrs, nil
}

// upnpUpdateThread maintains the existing 20-minute lease. A failed
// address lookup or registration must not stop subsequent renewals.
func (s *server) upnpUpdateThread() {
	defer s.wg.Done()
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()
	s.mappingStopErr = s.maintainPortMapping(ticker.C)
}

// maintainPortMapping acquires a lease immediately and renews it until
// shutdown. Only remove mappings the gateway actually granted to this node.
func (s *server) maintainPortMapping(renew <-chan time.Time) error {
	port, err := strconv.ParseUint(s.chainParams.DefaultPort, 10, 16)
	if err != nil || port == 0 {
		return fmt.Errorf("invalid UPnP port %q", s.chainParams.DefaultPort)
	}
	internal := int(port)
	var external int
	var advertised bool
	var cleanupErr error
	release := func() {
		if external == 0 {
			return
		}
		if advertised {
			s.addrManager.SetMappedLocalAddress(nil)
			advertised = false
		}
		err := s.nat.DeletePortMapping("tcp", external, internal)
		if err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf(
				"remove UPnP mapping %d: %w", external, err))
		}
	}

out:
	for atomic.LoadInt32(&s.shutdown) == 0 {
		select {
		case <-s.quit:
			break out
		default:
		}

		mapped, err := s.nat.AddPortMapping("tcp", internal, internal,
			"btcd listen port", 20*60)
		switch {
		case err != nil:
			srvrLog.Warnf("Can't add UPnP port mapping: %v", err)
		case mapped <= 0 || mapped > math.MaxUint16:
			srvrLog.Warnf("Invalid UPnP external port %d", mapped)
		default:
			if mapped != external {
				release()
				external = mapped
			}
			select {
			case <-s.quit:
				break out
			default:
			}
			if atomic.LoadInt32(&s.shutdown) != 0 {
				break out
			}
			if !advertised {
				advertised = s.advertiseMappedAddress(uint16(mapped))
			}
		}

		select {
		case <-s.quit:
			break out
		case <-renew:
		}
	}
	release()
	return cleanupErr
}

// advertiseMappedAddress reports success only after the address manager
// has accepted a routable address.
func (s *server) advertiseMappedAddress(port uint16) bool {
	ip, err := s.nat.GetExternalAddress()
	if err != nil {
		srvrLog.Warnf("UPnP can't get external address: %v", err)
		return false
	}
	if ip.To16() == nil {
		srvrLog.Warn("Invalid UPnP external address")
		return false
	}
	na := wire.NetAddressV2FromBytes(time.Now(), s.services, ip, port)
	if !s.addrManager.SetMappedLocalAddress(na) {
		srvrLog.Warnf("Skipping unroutable UPnP address %v", ip)
		return false
	}
	srvrLog.Infof("Bound via UPnP to %s", addrmgr.NetAddressKey(na))
	return true
}

// closeListeners attempts every close even when one listener fails.
func closeListeners(listeners []net.Listener) error {
	var result error
	for _, l := range listeners {
		if err := l.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			result = errors.Join(result, fmt.Errorf("close listener %v: %w", l.Addr(), err))
		}
	}
	return result
}

// bindListeners keeps any working address. When none of the configured
// addresses can be bound, return the actual errors to the startup caller.
func bindListeners(addrs []net.Addr, listen func(string, string) (net.Listener, error),
	warnf func(string, ...interface{})) ([]net.Listener, error) {

	var failures []error
	listeners := make([]net.Listener, 0, len(addrs))
	for _, addr := range addrs {
		listener, err := listen(addr.Network(), addr.String())
		if err != nil {
			warnf("Can't listen on %s: %v", addr, err)
			failures = append(failures, err)
			continue
		}
		listeners = append(listeners, listener)
	}
	if len(listeners) == 0 && len(failures) != 0 {
		return nil, errors.Join(failures...)
	}
	return listeners, nil
}

// setupRPCListeners returns a slice of listeners that are configured for use
// with the RPC server depending on the configuration settings for listen
// addresses and TLS.
func setupRPCListeners() ([]net.Listener, error) {
	// Setup TLS if not disabled.
	listenFunc := net.Listen
	if !cfg.DisableTLS {
		// Generate the TLS cert and key file if both don't already
		// exist.
		if !fileExists(cfg.RPCKey) && !fileExists(cfg.RPCCert) {
			err := genCertPair(cfg.RPCCert, cfg.RPCKey)
			if err != nil {
				return nil, err
			}
		}
		keypair, err := tls.LoadX509KeyPair(cfg.RPCCert, cfg.RPCKey)
		if err != nil {
			return nil, err
		}

		tlsConfig := tls.Config{
			Certificates: []tls.Certificate{keypair},
			MinVersion:   tls.VersionTLS12,
		}

		// Change the standard net.Listen function to the tls one.
		listenFunc = func(net string, laddr string) (net.Listener, error) {
			return tls.Listen(net, laddr, &tlsConfig)
		}
	}

	netAddrs, err := parseListeners(cfg.RPCListeners)
	if err != nil {
		return nil, err
	}

	listeners, err := bindListeners(netAddrs, listenFunc, rpcsLog.Warnf)
	if err != nil {
		return nil, fmt.Errorf("RPCS: No valid listen address: %w", err)
	}
	return listeners, nil
}

// newServer returns a new btcd server configured to listen on addr for the
// bitcoin network type specified by chainParams.  Use start to begin accepting
// connections from peers.
func newServer(listenAddrs, agentBlacklist, agentWhitelist []string,
	db database.DB, chainParams *chaincfg.Params,
	interrupt <-chan struct{}) (result *server, err error) {

	services := defaultServices
	if cfg.NoPeerBloomFilters {
		services &^= wire.SFNodeBloom
	}
	if cfg.NoCFilters {
		services &^= wire.SFNodeCF
	}
	if cfg.Prune != 0 {
		services &^= wire.SFNodeNetwork
	}
	if !cfg.V2Transport {
		services &^= wire.SFNodeP2PV2
	}

	amgr := addrmgr.New(cfg.DataDir, btcdLookup)

	var listeners []net.Listener
	var nat NAT
	if !cfg.DisableListen {
		var err error
		listeners, nat, err = initListeners(amgr, listenAddrs, services)
		if err != nil {
			return nil, err
		}
		if len(listeners) == 0 {
			return nil, errors.New("no valid listen address")
		}
	}

	if len(agentBlacklist) > 0 {
		srvrLog.Infof("User-agent blacklist %s", agentBlacklist)
	}
	if len(agentWhitelist) > 0 {
		srvrLog.Infof("User-agent whitelist %s", agentWhitelist)
	}

	s := server{
		chainParams:          chainParams,
		addrManager:          amgr,
		newPeers:             make(chan *serverPeer, cfg.MaxPeers),
		donePeers:            make(chan *serverPeer, cfg.MaxPeers),
		banPeers:             make(chan *serverPeer, cfg.MaxPeers),
		query:                make(chan interface{}),
		relayInv:             make(chan relayMsg, cfg.MaxPeers),
		broadcast:            make(chan broadcastMsg, cfg.MaxPeers),
		quit:                 make(chan struct{}),
		shutdownDone:         make(chan struct{}),
		modifyRebroadcastInv: make(chan interface{}),
		peerHeightsUpdate:    make(chan updatePeerHeightsMsg),
		nat:                  nat,
		db:                   db,
		timeSource:           blockchain.NewMedianTime(),
		services:             services,
		sigCache:             txscript.NewSigCache(cfg.SigCacheMaxSize),
		hashCache:            txscript.NewHashCache(cfg.SigCacheMaxSize),
		cfCheckptCaches:      make(map[wire.FilterType][]cfHeaderKV),
		agentBlacklist:       slices.Clone(agentBlacklist),
		agentWhitelist:       slices.Clone(agentWhitelist),
	}

	// Until construction completes, a failed index, peer, or RPC setup
	// must leave the addresses available for a retry. The connection
	// manager owns the peer listeners once created.
	var rpcListeners []net.Listener
	defer func() {
		if result != nil {
			return
		}
		if s.connManager != nil {
			s.connManager.Stop()
		} else if closeErr := closeListeners(listeners); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		if closeErr := closeListeners(rpcListeners); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()

	// Create the transaction and address indexes if needed.
	//
	// CAUTION: the txindex needs to be first in the indexes array because
	// the addrindex uses data from the txindex during catchup.  If the
	// addrindex is run first, it may not have the transactions from the
	// current block indexed.
	var indexes []indexers.Indexer
	if cfg.TxIndex || cfg.AddrIndex {
		// Enable transaction index if address index is enabled since it
		// requires it.
		if !cfg.TxIndex {
			indxLog.Infof("Transaction index enabled because it " +
				"is required by the address index")
			cfg.TxIndex = true
		} else {
			indxLog.Info("Transaction index is enabled")
		}

		s.txIndex = indexers.NewTxIndex(db)
		indexes = append(indexes, s.txIndex)
	}
	if cfg.AddrIndex {
		indxLog.Info("Address index is enabled")
		s.addrIndex = indexers.NewAddrIndex(db, chainParams)
		indexes = append(indexes, s.addrIndex)
	}
	if !cfg.NoCFilters {
		indxLog.Info("Committed filter index is enabled")
		s.cfIndex = indexers.NewCfIndex(db, chainParams)
		indexes = append(indexes, s.cfIndex)
	}
	if chaincfg.IsOBTC(chainParams) {
		indxLog.Info("OBTC expiry commitment state is enabled")
		var err error
		s.expiryIndex, err = expiryindex.NewExpiryIndex(db, chainParams)
		if err != nil {
			return nil, err
		}
		indexes = append(indexes, s.expiryIndex)
		if cfg.ExpiryIndex {
			indxLog.Info("OBTC expiry scan/RPC features are enabled")
		} else {
			indxLog.Info("OBTC expiry scan/RPC features are disabled; consensus state remains enabled")
		}
	} else if cfg.ExpiryIndex {
		indxLog.Info("ExpiryIndex requires OBTC network - skipping")
	}

	// Create an index manager if any of the optional indexes are enabled.
	var indexManager blockchain.IndexManager
	if len(indexes) > 0 {
		indexManager = cfg.snapshotManager(&s, indexers.NewManager(db, indexes))
		indexManager = cfg.sharedManager(&s, indexManager)
	}

	// Merge given checkpoints with the default ones unless they are disabled.
	var checkpoints []chaincfg.Checkpoint
	if !cfg.DisableCheckpoints {
		checkpoints = mergeCheckpoints(s.chainParams.Checkpoints, cfg.addCheckpoints)
	}

	// Log that the node is pruned.
	if cfg.Prune != 0 {
		btcdLog.Infof("Prune set to %d MiB", cfg.Prune)
	}

	// Create a new block chain instance with the appropriate configuration.
	var reapPrefixSource blockchain.ReapPrefixSource
	if s.expiryIndex != nil {
		reapPrefixSource = s.expiryIndex
	}
	s.chain, err = blockchain.New(&blockchain.Config{
		DB:           s.db,
		Interrupt:    interrupt,
		ChainParams:  s.chainParams,
		Checkpoints:  checkpoints,
		TimeSource:   s.timeSource,
		SigCache:     s.sigCache,
		IndexManager: indexManager,
		IndexManagerSetup: func(chain *blockchain.BlockChain) error {
			if s.expiryIndex != nil {
				accessor := blockchain.NewExpiryChainAccessor(chain)
				s.expiryIndex.SetChainAccessor(accessor)

				// Defer the reset to expiry index initialization so
				// earlier optional indexes can report startup errors
				// before the current expiry data is discarded.
				if cfg.ReindexExpiry {
					s.expiryIndex.RequestReindex()
				}
			}
			return nil
		},
		ReapPrefixSource: reapPrefixSource,
		HashCache:        s.hashCache,
		Prune:            cfg.Prune * 1024 * 1024,
		UtxoCacheMaxSize: uint64(cfg.UtxoCacheMaxSizeMiB) * 1024 * 1024,
	})
	if err != nil {
		return nil, err
	}

	// Leave the saved estimate available for a retry until all remaining
	// initialization steps have succeeded.
	var haveEstimate bool
	err = db.View(func(tx database.Tx) error {
		data := tx.Metadata().Get(mempool.EstimateFeeDatabaseKey)
		if data != nil {
			haveEstimate = true
			estimator, err := mempool.RestoreFeeEstimator(data)
			if err != nil {
				peerLog.Errorf("Failed to restore fee estimator: %v", err)
			} else {
				s.feeEstimator = estimator
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read fee estimator: %w", err)
	}

	// A restored chain can have a different tip at the same height.
	// Reuse samples only when their last block is still the active tip.
	tip := s.chain.BestSnapshot()
	if s.feeEstimator == nil || !s.feeEstimator.TracksTip(tip.Height, tip.Hash) {
		s.feeEstimator = mempool.NewFeeEstimator(
			mempool.DefaultEstimateFeeMaxRollback,
			mempool.DefaultEstimateFeeMinRegisteredBlocks)
	}

	txC := mempool.Config{
		Policy: mempool.Policy{
			DisableRelayPriority: cfg.NoRelayPriority,
			AcceptNonStd:         cfg.RelayNonStd,
			FreeTxRelayLimit:     cfg.FreeTxRelayLimit,
			MaxOrphanTxs:         cfg.MaxOrphanTxs,
			MaxOrphanTxSize:      defaultMaxOrphanTxSize,
			MaxSigOpCostPerTx:    blockchain.MaxBlockSigOpsCost / 4,
			MinRelayTxFee:        cfg.minRelayTxFee,
			MaxTxVersion:         2,
			RejectReplacement:    cfg.RejectReplacement,
		},
		ChainParams:    chainParams,
		FetchUtxoView:  s.chain.FetchUtxoView,
		BestHeight:     func() int32 { return s.chain.BestSnapshot().Height },
		MedianTimePast: func() time.Time { return s.chain.BestSnapshot().MedianTime },
		CalcSequenceLock: func(tx *btcutil.Tx, view *blockchain.UtxoViewpoint) (*blockchain.SequenceLock, error) {
			return s.chain.CalcSequenceLock(tx, view, true)
		},
		IsDeploymentActive: s.chain.IsDeploymentActive,
		SigCache:           s.sigCache,
		HashCache:          s.hashCache,
		AddrIndex:          s.addrIndex,
		FeeEstimator:       s.feeEstimator,
	}
	s.txMemPool = mempool.New(&txC)

	s.syncManager, err = netsync.New(&netsync.Config{
		PeerNotifier:       &s,
		Chain:              s.chain,
		TxMemPool:          s.txMemPool,
		ChainParams:        s.chainParams,
		DisableCheckpoints: cfg.DisableCheckpoints,
		MaxPeers:           cfg.MaxPeers,
		FeeEstimator:       s.feeEstimator,
		BeforeFinalFlush: func() {
			if s.rpcServer != nil {
				s.rpcServer.stopBranchChanges()
			}
		},
	})
	if err != nil {
		return nil, err
	}

	// Create the mining policy and block template generator based on the
	// configuration options.
	//
	// NOTE: The CPU miner relies on the mempool, so the mempool has to be
	// created before calling the function to create the CPU miner.
	policy := mining.Policy{
		BlockMinWeight:    cfg.BlockMinWeight,
		BlockMaxWeight:    cfg.BlockMaxWeight,
		BlockMinSize:      cfg.BlockMinSize,
		BlockMaxSize:      cfg.BlockMaxSize,
		BlockPrioritySize: cfg.BlockPrioritySize,
		TxMinFreeFee:      cfg.minRelayTxFee,
	}
	blockTemplateGenerator := mining.NewBlkTmplGenerator(&policy,
		s.chainParams, s.txMemPool, s.chain, s.timeSource,
		s.sigCache, s.hashCache)
	if s.expiryIndex != nil {
		blockTemplateGenerator.SetExpiryCommitmentSource(s.expiryIndex)
		if cfg.ExpiryIndex {
			blockTemplateGenerator.SetREAPIndex(s.expiryIndex)
		}
	}
	s.cpuMiner = cpuminer.New(&cpuminer.Config{
		ChainParams:            chainParams,
		BlockTemplateGenerator: blockTemplateGenerator,
		MiningAddrs:            cfg.miningAddrs,
		ProcessBlock:           s.syncManager.ProcessBlock,
		ConnectedCount:         s.ConnectedCount,
		IsCurrent:              s.syncManager.IsCurrent,
	})

	// Only setup a function to return new addresses to connect to when
	// not running in connect-only mode.  The simulation network is always
	// in connect-only mode since it is only intended to connect to
	// specified peers and actively avoid advertising and connecting to
	// discovered peers in order to prevent it from becoming a public test
	// network.
	var newAddressFunc func() (net.Addr, error)
	if !cfg.SimNet && len(cfg.ConnectPeers) == 0 {
		newAddressFunc = s.newOutboundAddress
	}

	// Create a connection manager.
	targetOutbound := defaultTargetOutbound
	if cfg.MaxPeers < targetOutbound {
		targetOutbound = cfg.MaxPeers
	}
	cmgr, err := connmgr.New(&connmgr.Config{
		Listeners:      listeners,
		OnAccept:       s.inboundPeerConnected,
		RetryDuration:  connectionRetryInterval,
		TargetOutbound: uint32(targetOutbound),
		Dial:           btcdDial,
		OnConnection:   s.outboundPeerConnected,
		GetNewAddress:  newAddressFunc,
	})
	if err != nil {
		return nil, err
	}
	s.connManager = cmgr

	s.p2pDowngrader = peer.NewP2PDowngrader(uint(targetOutbound) + 1)

	// Start up persistent peers.
	permanentPeers := cfg.ConnectPeers
	if len(permanentPeers) == 0 {
		permanentPeers = cfg.AddPeers
	}
	for _, addr := range permanentPeers {
		netAddr, err := addrStringToNetAddr(addr)
		if err != nil {
			return nil, err
		}

		if s.persistentRequest(netAddr.String()) == nil {
			s.connectOutbound(addr, netAddr, true)
		}
	}

	if !cfg.DisableRPC {
		// Setup listeners for the configured RPC listen addresses and
		// TLS settings.
		rpcListeners, err = setupRPCListeners()
		if err != nil {
			return nil, err
		}
		if len(rpcListeners) == 0 {
			return nil, errors.New("RPCS: No valid listen address")
		}

		rpcExpiryIndex := s.expiryIndex
		if !cfg.ExpiryIndex {
			rpcExpiryIndex = nil
		}

		s.rpcServer, err = newRPCServer(&rpcserverConfig{
			Listeners:    rpcListeners,
			StartupTime:  s.startupTime,
			ConnMgr:      &rpcConnManager{&s},
			SyncMgr:      &rpcSyncMgr{&s, s.syncManager},
			TimeSource:   s.timeSource,
			Chain:        s.chain,
			ChainParams:  chainParams,
			DB:           db,
			TxMemPool:    s.txMemPool,
			Generator:    blockTemplateGenerator,
			CPUMiner:     s.cpuMiner,
			TxIndex:      s.txIndex,
			AddrIndex:    s.addrIndex,
			CfIndex:      s.cfIndex,
			ExpiryIndex:  rpcExpiryIndex,
			FeeEstimator: s.feeEstimator,
		})
		if err != nil {
			return nil, err
		}
	}

	// Consume a restored or discarded estimate only once. A crash after
	// startup must not replay it against a different chain of equal height.
	if haveEstimate {
		err = db.Update(func(tx database.Tx) error {
			return tx.Metadata().Delete(mempool.EstimateFeeDatabaseKey)
		})
		if err != nil {
			return nil, fmt.Errorf("remove saved fee estimator: %w", err)
		}
	}
	return &s, nil
}

// initListeners initializes the configured net listeners and adds any bound
// addresses to the address manager. Returns the listeners and a NAT interface,
// which is non-nil if UPnP is in use.
func initListeners(amgr *addrmgr.AddrManager, listenAddrs []string, services wire.ServiceFlag) ([]net.Listener, NAT, error) {
	// Listen for TCP connections at the configured addresses
	netAddrs, err := parseListeners(listenAddrs)
	if err != nil {
		return nil, nil, err
	}

	listeners, err := bindListeners(netAddrs, net.Listen, srvrLog.Warnf)
	if err != nil {
		return nil, nil, fmt.Errorf("no valid listen address: %w", err)
	}

	var nat NAT
	if len(cfg.ExternalIPs) != 0 {
		defaultPort := activeNetParams.DefaultPort
		if _, err := advertisedPort(defaultPort); err != nil {
			return nil, nil, errors.Join(err, closeListeners(listeners))
		}

		for _, sip := range cfg.ExternalIPs {
			host, portstr, err := net.SplitHostPort(normalizeAddress(sip, defaultPort))
			if err != nil {
				srvrLog.Warnf("Skipping external address %q: %v", sip, err)
				continue
			}
			eport, err := advertisedPort(portstr)
			if err != nil {
				srvrLog.Warnf("Skipping external address %q: %v", sip, err)
				continue
			}
			na, err := amgr.HostToNetAddress(host, eport, services)
			if err != nil {
				srvrLog.Warnf("Not adding %s as externalip: %v", sip, err)
				continue
			}

			err = amgr.AddLocalAddress(na, addrmgr.ManualPrio)
			if err != nil {
				amgrLog.Warnf("Skipping specified external IP: %v", err)
			}
		}
	} else {
		if cfg.Upnp {
			var err error
			nat, err = Discover()
			if err != nil {
				srvrLog.Warnf("Can't discover upnp: %v", err)
			}
			// nil nat here is fine, just means no upnp on network.
		}

		// Add bound addresses to address manager to be advertised to peers.
		for _, listener := range listeners {
			addr := listener.Addr().String()
			err := addLocalAddress(amgr, addr, services)
			if err != nil {
				amgrLog.Warnf("Skipping bound address %s: %v", addr, err)
			}
		}
	}

	return listeners, nat, nil
}

// newOutboundAddress selects an automatic connection target, preserving
// group diversity and gradually relaxing recency and port preferences.
func (s *server) newOutboundAddress() (net.Addr, error) {
	for tries := 0; tries < 100; tries++ {
		if atomic.LoadInt32(&s.shutdown) != 0 {
			break
		}
		addr := s.addrManager.GetAddress()
		if addr == nil {
			break
		}

		// Check group diversity first. The peer handler can exit while
		// the query is outstanding, which also yields a count of zero.
		na := addr.NetAddress()
		if na.Port == 0 || s.OutboundGroupCount(addrmgr.GroupKey(na)) != 0 {
			continue
		}
		if atomic.LoadInt32(&s.shutdown) != 0 {
			break
		}

		// Allow recently tried nodes after 30 misses, and alternate
		// ports after 50 misses.
		if tries < 30 && time.Since(addr.LastAttempt()) < 10*time.Minute {
			continue
		}
		if tries < 50 && strconv.Itoa(int(na.Port)) != s.chainParams.DefaultPort {
			continue
		}

		// An unusable destination should not affect the retry history.
		target, err := addrStringToNetAddr(addrmgr.NetAddressKey(na))
		if err != nil {
			return nil, err
		}
		s.addrManager.Attempt(na)
		return target, nil
	}

	return nil, errors.New("no valid connect address")
}

// addrStringToNetAddr takes an address in the form of 'host:port' and returns
// a net.Addr which maps to the original address with any host names resolved
// to IP addresses.  It also handles tor addresses properly by returning a
// net.Addr that encapsulates the address.
func addrStringToNetAddr(addr string) (net.Addr, error) {
	host, strPort, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}

	if host == "" {
		return nil, errors.New("missing outbound host")
	}

	// A remote endpoint needs a nonzero TCP port. Reject unusable
	// targets before resolving the name or registering a retry.
	port, err := strconv.ParseUint(strPort, 10, 16)
	if err != nil || port == 0 {
		return nil, fmt.Errorf("invalid outbound port %q", strPort)
	}

	// Skip if host is already an IP address.
	if ip := net.ParseIP(host); ip != nil {
		return &net.TCPAddr{
			IP:   ip,
			Port: int(port),
		}, nil
	}

	// Tor addresses cannot be resolved to an IP, so just return an onion
	// address instead.
	if strings.HasSuffix(host, ".onion") {
		if cfg.NoOnion {
			return nil, errors.New("tor has been disabled")
		}

		return &onionAddr{addr: addr}, nil
	}

	// Attempt to look up an IP address associated with the parsed host.
	ips, err := btcdLookup(host)
	if err != nil {
		return nil, err
	}
	// Match the address manager's first valid result and retain a
	// private copy for subsequent retries of a persistent request.
	for _, ip := range ips {
		if ip.To16() != nil {
			return &net.TCPAddr{IP: bytes.Clone(ip), Port: int(port)}, nil
		}
	}
	return nil, fmt.Errorf("no addresses found for %s", host)
}

// advertisedPort validates a port after binding. Port zero may request
// an ephemeral listener, but cannot identify a reachable endpoint.
func advertisedPort(value string) (uint16, error) {
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil {
		return 0, fmt.Errorf("invalid advertised port %q: %w", value, err)
	}
	if port == 0 {
		return 0, errors.New("advertised port must be positive")
	}
	return uint16(port), nil
}

// addLocalAddress adds an address that this node is listening on to the
// address manager so that it may be relayed to peers.
func addLocalAddress(addrMgr *addrmgr.AddrManager, addr string, services wire.ServiceFlag) error {
	return registerBoundAddress(addrMgr, addr, services, net.InterfaceAddrs)
}

func registerBoundAddress(addrMgr *addrmgr.AddrManager, addr string, services wire.ServiceFlag,
	interfaces func() ([]net.Addr, error)) error {

	// A bound listener supplies a numeric endpoint, possibly with an
	// IPv6 zone. It never needs a hostname lookup.
	listener, err := netip.ParseAddrPort(addr)
	if err != nil {
		return err
	}
	if listener.Port() == 0 {
		return errors.New("bound listener has no assigned port")
	}
	host := listener.Addr().Unmap()
	add := func(ip net.IP) {
		na := wire.NetAddressV2FromBytes(time.Now(), services, ip, listener.Port())
		// Loopback, private and link-local bindings are normal. They
		// can accept connections without being advertised to peers.
		if err := addrMgr.AddLocalAddress(na, addrmgr.BoundPrio); err != nil {
			amgrLog.Debugf("Skipping interface address: %v", err)
		}
	}
	if !host.IsUnspecified() {
		add(host.AsSlice())
		return nil
	}

	addrs, err := interfaces()
	if err != nil {
		return err
	}
	for _, addr := range addrs {
		var ip net.IP
		switch v := addr.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		default:
			continue
		}
		value, ok := netip.AddrFromSlice(ip)
		if ok && value.Unmap().Is4() == host.Is4() {
			add(value.Unmap().AsSlice())
		}
	}
	return nil
}

// dynamicTickDuration is a convenience function used to dynamically choose a
// tick duration based on remaining time.  It is primarily used during
// server shutdown to make shutdown warnings more frequent as the shutdown time
// approaches.
func dynamicTickDuration(remaining time.Duration) time.Duration {
	switch {
	case remaining <= time.Second*5:
		return time.Second
	case remaining <= time.Second*15:
		return time.Second * 5
	case remaining <= time.Minute:
		return time.Second * 15
	case remaining <= time.Minute*5:
		return time.Minute
	case remaining <= time.Minute*15:
		return time.Minute * 5
	case remaining <= time.Hour:
		return time.Minute * 15
	}
	return time.Hour
}

// isWhitelisted returns whether the IP address is included in the whitelisted
// networks and IPs.
func isWhitelisted(addr net.Addr) bool {
	if len(cfg.whitelists) == 0 {
		return false
	}

	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		srvrLog.Warnf("Unable to SplitHostPort on '%s': %v", addr, err)
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		srvrLog.Warnf("Unable to parse IP '%s'", addr)
		return false
	}

	for _, ipnet := range cfg.whitelists {
		if ipnet.Contains(ip) {
			return true
		}
	}
	return false
}

// checkpointSorter implements sort.Interface to allow a slice of checkpoints to
// be sorted.
type checkpointSorter []chaincfg.Checkpoint

// Len returns the number of checkpoints in the slice.  It is part of the
// sort.Interface implementation.
func (s checkpointSorter) Len() int {
	return len(s)
}

// Swap swaps the checkpoints at the passed indices.  It is part of the
// sort.Interface implementation.
func (s checkpointSorter) Swap(i, j int) {
	s[i], s[j] = s[j], s[i]
}

// Less returns whether the checkpoint with index i should sort before the
// checkpoint with index j.  It is part of the sort.Interface implementation.
func (s checkpointSorter) Less(i, j int) bool {
	return s[i].Height < s[j].Height
}

// mergeCheckpoints returns two slices of checkpoints merged into one slice
// such that the checkpoints are sorted by height.  In the case the additional
// checkpoints contain a checkpoint with the same height as a checkpoint in the
// default checkpoints, the additional checkpoint will take precedence and
// overwrite the default one.
func mergeCheckpoints(defaultCheckpoints, additional []chaincfg.Checkpoint) []chaincfg.Checkpoint {
	// Create a map of the additional checkpoints to remove duplicates while
	// leaving the most recently-specified checkpoint.
	extra := make(map[int32]chaincfg.Checkpoint)
	for _, checkpoint := range additional {
		extra[checkpoint.Height] = checkpoint
	}

	// Add all default checkpoints that do not have an override in the
	// additional checkpoints.
	numDefault := len(defaultCheckpoints)
	checkpoints := make([]chaincfg.Checkpoint, 0, numDefault+len(extra))
	for _, checkpoint := range defaultCheckpoints {
		if _, exists := extra[checkpoint.Height]; !exists {
			checkpoints = append(checkpoints, checkpoint)
		}
	}

	// Append the additional checkpoints and return the sorted results.
	for _, checkpoint := range extra {
		checkpoints = append(checkpoints, checkpoint)
	}
	sort.Sort(checkpointSorter(checkpoints))
	return checkpoints
}

// HasUndesiredUserAgent determines whether the server should continue to pursue
// a connection with this peer based on its advertised user agent. It performs
// the following steps:
// 1) Reject the peer if it contains a blacklisted agent.
// 2) If no whitelist is provided, accept all user agents.
// 3) Accept the peer if it contains a whitelisted agent.
// 4) Reject all other peers.
func (sp *serverPeer) HasUndesiredUserAgent(blacklistedAgents,
	whitelistedAgents []string) bool {

	agent := sp.UserAgent()

	// First, if peer's user agent contains any blacklisted substring, we
	// will ignore the connection request.
	for _, blacklistedAgent := range blacklistedAgents {
		if strings.Contains(agent, blacklistedAgent) {
			srvrLog.Debugf("Ignoring peer %s, user agent "+
				"contains blacklisted user agent: %s", sp,
				agent)
			return true
		}
	}

	// If no whitelist is provided, we will accept all user agents.
	if len(whitelistedAgents) == 0 {
		return false
	}

	// Peer's user agent passed blacklist. Now check to see if it contains
	// one of our whitelisted user agents, if so accept.
	for _, whitelistedAgent := range whitelistedAgents {
		if strings.Contains(agent, whitelistedAgent) {
			return false
		}
	}

	// Otherwise, the peer's user agent was not included in our whitelist.
	// Ignore just in case it could stall the initial block download.
	srvrLog.Debugf("Ignoring peer %s, user agent: %s not found in "+
		"whitelist", sp, agent)

	return true
}
