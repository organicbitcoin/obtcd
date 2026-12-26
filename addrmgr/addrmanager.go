// Copyright (c) 2013-2016 The btcsuite developers
// Copyright (c) 2015-2018 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package addrmgr

import (
	"container/list"
	crand "crypto/rand" // for seeding
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/rand"
	randv2 "math/rand/v2"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

// PeersFileName is the address snapshot in the node's network data directory.
const PeersFileName = "peers.json"

// AddrManager provides a concurrency safe address manager for caching potential
// peers on the bitcoin network.
type AddrManager struct {
	mtx            sync.RWMutex
	fileMu         sync.Mutex // serializes loads and saves, protects loadErr
	loadErr        error
	peersFile      string
	lookupFunc     func(string) ([]net.IP, error)
	rand           *rand.Rand
	key            [32]byte
	addrIndex      map[string]*KnownAddress // address key to ka for all addrs.
	addrNew        [newBucketCount]map[string]*KnownAddress
	addrTried      [triedBucketCount]*list.List
	lifecycleMu    sync.Mutex
	started        bool
	shutdown       bool
	stopErr        error // written by the handler before wg.Done
	wg             sync.WaitGroup
	quit           chan struct{}
	nTried         int
	nNew           int
	lamtx          sync.Mutex
	localAddresses map[string]*localAddress
	mappedAddress  *wire.NetAddressV2 // Current gateway lease, protected by lamtx.
	version        int
}

type localAddress struct {
	na    *wire.NetAddressV2
	score AddressPriority
}

// AddressPriority type is used to describe the hierarchy of local address
// discovery methods.
type AddressPriority int

const (
	// InterfacePrio signifies the address is on a local interface
	InterfacePrio AddressPriority = iota

	// BoundPrio signifies the address has been explicitly bounded to.
	BoundPrio

	// UpnpPrio signifies the address was obtained from UPnP.
	UpnpPrio

	// HTTPPrio signifies the address was obtained from an external HTTP service.
	HTTPPrio

	// ManualPrio signifies the address was provided by --externalip.
	ManualPrio
)

const (
	// needAddressThreshold is the number of addresses under which the
	// address manager will claim to need more addresses.
	needAddressThreshold = 1000

	// dumpAddressInterval is the interval used to dump the address
	// cache to disk for future use.
	dumpAddressInterval = time.Minute * 10

	// triedBucketSize is the maximum number of addresses in each
	// tried address bucket.
	triedBucketSize = 256

	// triedBucketCount is the number of buckets we split tried
	// addresses over.
	triedBucketCount = 64

	// newBucketSize is the maximum number of addresses in each new address
	// bucket.
	newBucketSize = 64

	// newBucketCount is the number of buckets that we spread new addresses
	// over.
	newBucketCount = 1024

	// triedBucketsPerGroup is the number of tried buckets over which an
	// address group will be spread.
	triedBucketsPerGroup = 8

	// newBucketsPerGroup is the number of new buckets over which an
	// source address group will be spread.
	newBucketsPerGroup = 64

	// newBucketsPerAddress is the number of buckets a frequently seen new
	// address may end up in.
	newBucketsPerAddress = 8

	// numMissingDays is the number of days before which we assume an
	// address has vanished if we have not seen it announced  in that long.
	numMissingDays = 30

	// numRetries is the number of tried without a single success before
	// we assume an address is bad.
	numRetries = 3

	// maxFailures is the maximum number of failures we will accept without
	// a success before considering an address bad.
	maxFailures = 10

	// minBadDays is the number of days since the last success before we
	// will consider evicting an address.
	minBadDays = 7

	// getAddrMax is the most addresses that we will send in response
	// to a getAddr (in practise the most addresses we will return from a
	// call to AddressCache()).
	getAddrMax = 2500

	// getAddrPercent is the percentage of total addresses known that we
	// will share with a call to AddressCache.
	getAddrPercent = 23

	// serialisationVersion is the current version of the on-disk format.
	serialisationVersion = 2
)

// updateAddress is a helper function to either update an address already known
// to the address manager, or to add the address if not already known.
func (a *AddrManager) updateAddress(netAddr, srcAddr *wire.NetAddressV2) {
	// A source is part of every serialized address record. Reject
	// missing sources before changing either the index or a bucket.
	if srcAddr == nil || srcAddr.Addr == nil || !IsRoutable(netAddr) {
		return
	}

	addr := NetAddressKey(netAddr)
	ka := a.find(netAddr)
	if ka != nil {
		// TODO: only update addresses periodically.
		// Update the last seen time and services.
		// Keep indexed addresses immutable. AddressCache can then
		// finish copying the sample after releasing the read lock.
		newer := netAddr.Timestamp.After(ka.na.Timestamp)
		if newer || ka.na.Services&netAddr.Services != netAddr.Services {

			naCopy := *ka.na
			if newer {
				naCopy.Timestamp = netAddr.Timestamp
			}
			naCopy.AddService(netAddr.Services)
			ka.mtx.Lock()
			ka.na = &naCopy
			ka.mtx.Unlock()
		}

		// If already in tried, we have nothing to do here.
		if ka.tried {
			return
		}

		// Already at our max?
		if ka.refs == newBucketsPerAddress {
			return
		}

		// The more entries we have, the less likely we are to add more.
		// likelihood is 2N.
		factor := int32(2 * ka.refs)
		if a.rand.Int31n(factor) != 0 {
			return
		}
	} else {
		// Make a copy of the net address to avoid races since it is
		// updated elsewhere in the addrmanager code and would otherwise
		// change the actual netaddress on the peer.
		netAddrCopy := *netAddr
		srcAddrCopy := *srcAddr
		ka = &KnownAddress{na: &netAddrCopy, srcAddr: &srcAddrCopy}
		a.addrIndex[addr] = ka
		a.nNew++
		// XXX time penalty?
	}

	bucket := a.getNewBucket(netAddr, srcAddr)

	// Already exists?
	if _, ok := a.addrNew[bucket][addr]; ok {
		return
	}

	// Enforce max addresses.
	if len(a.addrNew[bucket]) >= newBucketSize {
		log.Tracef("new bucket is full, expiring old")
		a.expireNew(bucket)
	}

	// Add to new bucket.
	ka.refs++
	a.addrNew[bucket][addr] = ka

	log.Tracef("Added new address %s for a total of %d addresses", addr,
		a.nTried+a.nNew)
}

// expireNew makes space in the new buckets by expiring the really bad entries.
// If no bad entries are available we look at a few and remove the oldest.
func (a *AddrManager) expireNew(bucket int) {
	// First see if there are any entries that are so bad we can just throw
	// them away. otherwise we throw away the oldest entry in the cache.
	// Bitcoind here chooses four random and just throws the oldest of
	// those away, but we keep track of oldest in the initial traversal and
	// use that information instead.
	var oldest *KnownAddress
	removed := false
	for k, v := range a.addrNew[bucket] {
		if v.isBad() {
			log.Tracef("expiring bad address %v", k)
			delete(a.addrNew[bucket], k)
			removed = true
			v.refs--
			if v.refs == 0 {
				a.nNew--
				delete(a.addrIndex, k)
			}
			continue
		}
		if oldest == nil {
			oldest = v
		} else if !v.na.Timestamp.After(oldest.na.Timestamp) {
			oldest = v
		}
	}

	if !removed && oldest != nil {
		key := NetAddressKey(oldest.na)
		log.Tracef("expiring oldest address %v", key)

		delete(a.addrNew[bucket], key)
		oldest.refs--
		if oldest.refs == 0 {
			a.nNew--
			delete(a.addrIndex, key)
		}
	}
}

// pickTried selects an address from the tried bucket to be evicted.
// We just choose the eldest. Bitcoind selects 4 random entries and throws away
// the older of them.
func (a *AddrManager) pickTried(bucket int) *list.Element {
	var oldest *KnownAddress
	var oldestElem *list.Element
	for e := a.addrTried[bucket].Front(); e != nil; e = e.Next() {
		ka := e.Value.(*KnownAddress)
		if oldest == nil || oldest.na.Timestamp.After(ka.na.Timestamp) {
			oldestElem = e
			oldest = ka
		}

	}
	return oldestElem
}

func (a *AddrManager) getNewBucket(netAddr, srcAddr *wire.NetAddressV2) int {
	// bitcoind:
	// doublesha256(key + sourcegroup + int64(doublesha256(key + group + sourcegroup))%bucket_per_source_group) % num_new_buckets

	data1 := []byte{}
	data1 = append(data1, a.key[:]...)
	data1 = append(data1, []byte(GroupKey(netAddr))...)
	data1 = append(data1, []byte(GroupKey(srcAddr))...)
	hash1 := chainhash.DoubleHashB(data1)
	hash64 := binary.LittleEndian.Uint64(hash1)
	hash64 %= newBucketsPerGroup
	var hashbuf [8]byte
	binary.LittleEndian.PutUint64(hashbuf[:], hash64)
	data2 := []byte{}
	data2 = append(data2, a.key[:]...)
	data2 = append(data2, GroupKey(srcAddr)...)
	data2 = append(data2, hashbuf[:]...)

	hash2 := chainhash.DoubleHashB(data2)
	return int(binary.LittleEndian.Uint64(hash2) % newBucketCount)
}

func (a *AddrManager) getTriedBucket(netAddr *wire.NetAddressV2) int {
	// bitcoind hashes this as:
	// doublesha256(key + group + truncate_to_64bits(doublesha256(key)) % buckets_per_group) % num_buckets
	data1 := []byte{}
	data1 = append(data1, a.key[:]...)
	data1 = append(data1, []byte(NetAddressKey(netAddr))...)
	hash1 := chainhash.DoubleHashB(data1)
	hash64 := binary.LittleEndian.Uint64(hash1)
	hash64 %= triedBucketsPerGroup
	var hashbuf [8]byte
	binary.LittleEndian.PutUint64(hashbuf[:], hash64)
	data2 := []byte{}
	data2 = append(data2, a.key[:]...)
	data2 = append(data2, GroupKey(netAddr)...)
	data2 = append(data2, hashbuf[:]...)

	hash2 := chainhash.DoubleHashB(data2)
	return int(binary.LittleEndian.Uint64(hash2) % triedBucketCount)
}

// addressHandler is the main handler for the address manager.  It must be run
// as a goroutine.
func (a *AddrManager) addressHandler() {
	defer a.wg.Done()
	dumpAddressTicker := time.NewTicker(dumpAddressInterval)
	defer dumpAddressTicker.Stop()
out:
	for {
		select {
		case <-dumpAddressTicker.C:
			if err := a.savePeers(); err != nil {
				log.Errorf("Failed to save %s: %v", a.peersFile, err)
			}

		case <-a.quit:
			break out
		}
	}
	a.stopErr = a.savePeers()
	if a.stopErr != nil {
		log.Errorf("Failed to save %s: %v", a.peersFile, a.stopErr)
	}
	log.Trace("Address handler done")
}

// DeserializeNetAddress converts a given address string to a *wire.NetAddress.
func (a *AddrManager) DeserializeNetAddress(addr string,
	services wire.ServiceFlag) (*wire.NetAddressV2, error) {

	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return nil, err
	}

	return a.HostToNetAddress(host, uint16(port), services)
}

// Start begins the core address handler which manages a pool of known
// addresses, timeouts, and interval based writes.
func (a *AddrManager) Start() {
	// Serialize the initial load and wg.Add with shutdown.
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	if a.started || a.shutdown {
		return
	}
	a.started = true

	log.Trace("Starting address manager")

	// Load peers we already know about from file.
	if err := a.loadPeers(); err != nil {
		log.Errorf("Failed to load %s, continuing in memory: %v", a.peersFile, err)
	}

	// Start the address ticker to save addresses periodically.
	a.wg.Add(1)
	go a.addressHandler()
}

// Stop gracefully shuts down the address manager. All callers wait for
// the final save and receive its result. Start after Stop has no effect.
func (a *AddrManager) Stop() error {
	a.lifecycleMu.Lock()
	if !a.shutdown {
		a.shutdown = true
		log.Infof("Address manager shutting down")
		close(a.quit)
	}
	a.lifecycleMu.Unlock()

	a.wg.Wait()
	return a.stopErr
}

// AddAddresses adds new addresses to the address manager.  It enforces a max
// number of addresses and silently ignores duplicate addresses.  It is
// safe for concurrent access.
func (a *AddrManager) AddAddresses(addrs []*wire.NetAddressV2, srcAddr *wire.NetAddressV2) {
	a.mtx.Lock()
	defer a.mtx.Unlock()

	for _, na := range addrs {
		a.updateAddress(na, srcAddr)
	}
}

// AddAddress adds a new address to the address manager.  It enforces a max
// number of addresses and silently ignores duplicate addresses.  It is
// safe for concurrent access.
func (a *AddrManager) AddAddress(addr, srcAddr *wire.NetAddressV2) {
	a.mtx.Lock()
	defer a.mtx.Unlock()

	a.updateAddress(addr, srcAddr)
}

// AddAddressByIP adds an address where we are given an ip:port and not a
// wire.NetAddress.
func (a *AddrManager) AddAddressByIP(addrIP string) error {
	// Split IP and port
	addr, portStr, err := net.SplitHostPort(addrIP)
	if err != nil {
		return err
	}
	// Put it in wire.Netaddress
	ip := net.ParseIP(addr)
	if ip == nil {
		return fmt.Errorf("invalid ip address %s", addr)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return fmt.Errorf("invalid port %s: %v", portStr, err)
	}
	na := wire.NetAddressV2FromBytes(time.Now(), 0, ip, uint16(port))
	a.AddAddress(na, na) // XXX use correct src address
	return nil
}

// NumAddresses returns the number of addresses known to the address manager.
func (a *AddrManager) numAddresses() int {
	return a.nTried + a.nNew
}

// NumAddresses returns the number of addresses known to the address manager.
func (a *AddrManager) NumAddresses() int {
	a.mtx.RLock()
	defer a.mtx.RUnlock()

	return a.numAddresses()
}

// NeedMoreAddresses returns whether or not the address manager needs more
// addresses.
func (a *AddrManager) NeedMoreAddresses() bool {
	a.mtx.RLock()
	defer a.mtx.RUnlock()

	return a.numAddresses() < needAddressThreshold
}

// AddressCache returns a random sample of known addresses. Callers may
// edit the returned records without changing the manager's index.
func (a *AddrManager) AddressCache() []*wire.NetAddressV2 {
	selected := a.sampleAddresses()
	if len(selected) == 0 {
		return nil
	}

	// Copy only the chosen records after releasing the read lock.
	values := make([]wire.NetAddressV2, len(selected))
	for i, addr := range selected {
		values[i] = *addr
		selected[i] = &values[i]
	}
	randv2.Shuffle(len(selected), func(i, j int) {
		selected[i], selected[j] = selected[j], selected[i]
	})
	return selected
}

// sampleAddresses picks a uniform subset of the index while holding the
// read lock. One bit per entry and at most getAddrMax draws suffice.
// Indexed addresses are immutable once published.
func (a *AddrManager) sampleAddresses() []*wire.NetAddressV2 {
	a.mtx.RLock()
	defer a.mtx.RUnlock()

	n := min(len(a.addrIndex)*getAddrPercent/100, getAddrMax)
	if n == 0 {
		return nil
	}
	total := len(a.addrIndex)
	// Floyd's sampling algorithm chooses n distinct map iteration
	// positions with one random draw per position.
	chosen := make([]uint64, (total+63)/64)
	has := func(i int) bool {
		return chosen[i/64]&(uint64(1)<<(i%64)) != 0
	}
	for i := total - n; i < total; i++ {
		j := randv2.IntN(i + 1)
		if has(j) {
			j = i
		}
		chosen[j/64] |= uint64(1) << (j % 64)
	}

	selected := make([]*wire.NetAddressV2, 0, n)
	i := 0
	for _, ka := range a.addrIndex {
		if has(i) {
			selected = append(selected, ka.na)
		}
		i++
	}
	return selected
}

// initBuckets allocates the address index and its empty bucket tables.
func (a *AddrManager) initBuckets() {
	a.addrIndex = make(map[string]*KnownAddress)
	a.nNew, a.nTried = 0, 0
	for i := range a.addrNew {
		a.addrNew[i] = make(map[string]*KnownAddress)
	}
	for i := range a.addrTried {
		a.addrTried[i] = list.New()
	}
}

// HostToNetAddress returns the address for a literal host or the first
// usable IP supplied by the configured resolver. Onion names are handled
// locally, including when the suffix is upper case.
func (a *AddrManager) HostToNetAddress(host string, port uint16,
	services wire.ServiceFlag) (*wire.NetAddressV2, error) {

	if ip := net.ParseIP(host); ip != nil {
		return wire.NetAddressV2FromBytes(time.Now(), services, ip, port), nil
	}

	name := strings.ToLower(strings.TrimSuffix(host, "."))
	if label, ok := strings.CutSuffix(name, ".onion"); ok {
		if len(name) != wire.TorV2EncodedSize && len(name) != wire.TorV3EncodedSize {
			return nil, fmt.Errorf("invalid onion address length")
		}
		enc := base32.StdEncoding.WithPadding(base32.NoPadding)
		data, err := enc.DecodeString(strings.ToUpper(label))
		if err != nil {
			return nil, err
		}

		// For v3 only the public key goes on the wire. Reconstruct the
		// full name to verify the checksum and version before using it.
		if len(name) == wire.TorV3EncodedSize {
			if len(data) != wire.TorV3Size+3 {
				return nil, fmt.Errorf("invalid v3 onion address length")
			}
			data = data[:wire.TorV3Size]
		}
		na := wire.NetAddressV2FromBytes(time.Now(), services, data, port)
		if na.Addr == nil || na.Addr.String() != name {
			return nil, fmt.Errorf("invalid onion address")
		}
		return na, nil
	}

	if host == "" || a.lookupFunc == nil {
		return nil, fmt.Errorf("cannot resolve host %q", host)
	}
	ips, err := a.lookupFunc(host)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if ip.To16() != nil {
			return wire.NetAddressV2FromBytes(time.Now(), services, ip, port), nil
		}
	}
	return nil, fmt.Errorf("no addresses found for %s", host)
}

// NetAddressKey returns a string key in the form of ip:port for IPv4 addresses
// or [ip]:port for IPv6 addresses. It also handles onion v2 and v3 addresses.
// An incomplete address has no lookup key and returns the empty string.
func NetAddressKey(na *wire.NetAddressV2) string {
	if na == nil || na.Addr == nil {
		return ""
	}
	port := strconv.FormatUint(uint64(na.Port), 10)

	return net.JoinHostPort(na.Addr.String(), port)
}

// GetAddress returns a single address that should be routable.  It picks a
// random one from the possible addresses with preference given to ones that
// have not been used recently and should not pick 'close' addresses
// consecutively.
func (a *AddrManager) GetAddress() *KnownAddress {
	// Protect concurrent access.
	a.mtx.Lock()
	defer a.mtx.Unlock()

	if a.numAddresses() == 0 {
		return nil
	}

	// Use a 50% chance for choosing between tried and new table entries.
	if a.nTried > 0 && (a.nNew == 0 || a.rand.Intn(2) == 0) {
		// Tried entry.
		factor := 1.0
		for {
			// pick a random bucket.
			bucket := a.rand.Intn(len(a.addrTried))
			if a.addrTried[bucket].Len() == 0 {
				continue
			}

			// Pick a random entry in the list
			e := a.addrTried[bucket].Front()
			for i :=
				a.rand.Int63n(int64(a.addrTried[bucket].Len())); i > 0; i-- {
				e = e.Next()
			}
			ka := e.Value.(*KnownAddress)
			randval := a.rand.Intn(addressChanceScale)
			if float64(randval) < (factor * ka.chance() * addressChanceScale) {
				log.Tracef("Selected %v from tried bucket",
					NetAddressKey(ka.na))
				return ka
			}
			factor *= 1.2
		}
	} else {
		// new node.
		// XXX use a closure/function to avoid repeating this.
		factor := 1.0
		for {
			// Pick a random bucket.
			bucket := a.rand.Intn(len(a.addrNew))
			if len(a.addrNew[bucket]) == 0 {
				continue
			}
			// Then, a random entry in it.
			var ka *KnownAddress
			nth := a.rand.Intn(len(a.addrNew[bucket]))
			for _, value := range a.addrNew[bucket] {
				if nth == 0 {
					ka = value
					break
				}
				nth--
			}
			randval := a.rand.Intn(addressChanceScale)
			if float64(randval) < (factor * ka.chance() * addressChanceScale) {
				log.Tracef("Selected %v from new bucket",
					NetAddressKey(ka.na))
				return ka
			}
			factor *= 1.2
		}
	}
}

func (a *AddrManager) find(addr *wire.NetAddressV2) *KnownAddress {
	return a.addrIndex[NetAddressKey(addr)]
}

// Attempt increases the given address' attempt counter and updates
// the last attempt time.
func (a *AddrManager) Attempt(addr *wire.NetAddressV2) {
	a.mtx.Lock()
	defer a.mtx.Unlock()

	// find address.
	// Surely address will be in tried by now?
	ka := a.find(addr)
	if ka == nil {
		return
	}
	// set last tried time to now
	now := time.Now()
	ka.mtx.Lock()
	if ka.attempts < math.MaxInt {
		ka.attempts++
	}
	ka.lastattempt = now
	ka.mtx.Unlock()
}

// Connected marks the given address as currently connected and working at the
// current time.  The address must already be known to AddrManager else it will
// be ignored.
func (a *AddrManager) Connected(addr *wire.NetAddressV2) {
	a.mtx.Lock()
	defer a.mtx.Unlock()

	ka := a.find(addr)
	if ka == nil {
		return
	}

	// Update the time as long as it has been 20 minutes since last we did
	// so.
	now := time.Now()
	if now.After(ka.na.Timestamp.Add(time.Minute * 20)) {
		// ka.na is immutable, so replace it.
		naCopy := *ka.na
		naCopy.Timestamp = now
		ka.mtx.Lock()
		ka.na = &naCopy
		ka.mtx.Unlock()
	}
}

// Good marks the given address as good.  To be called after a successful
// connection and version exchange.  If the address is unknown to the address
// manager it will be ignored.
func (a *AddrManager) Good(addr *wire.NetAddressV2) {
	a.mtx.Lock()
	defer a.mtx.Unlock()

	ka := a.find(addr)
	if ka == nil {
		return
	}

	// ka.Timestamp is not updated here to avoid leaking information
	// about currently connected peers.
	now := time.Now()
	ka.mtx.Lock()
	ka.lastsuccess = now
	ka.lastattempt = now
	ka.attempts = 0
	ka.mtx.Unlock() // tried and refs synchronized via a.mtx

	// move to tried set, optionally evicting other addresses if need.
	if ka.tried {
		return
	}

	// ok, need to move it to tried.

	// remove from all new buckets.
	// record one of the buckets in question and call it the `first'
	addrKey := NetAddressKey(addr)
	oldBucket := -1
	for i := range a.addrNew {
		// we check for existence so we can record the first one
		if _, ok := a.addrNew[i][addrKey]; ok {
			delete(a.addrNew[i], addrKey)
			ka.refs--
			if oldBucket == -1 {
				oldBucket = i
			}
		}
	}
	a.nNew--

	if oldBucket == -1 {
		// What? wasn't in a bucket after all.... Panic?
		return
	}

	bucket := a.getTriedBucket(ka.na)

	// Room in this tried bucket?
	if a.addrTried[bucket].Len() < triedBucketSize {
		ka.tried = true
		a.addrTried[bucket].PushBack(ka)
		a.nTried++
		return
	}

	// No room, we have to evict something else.
	entry := a.pickTried(bucket)
	rmka := entry.Value.(*KnownAddress)

	// First bucket it would have been put in.
	newBucket := a.getNewBucket(rmka.na, rmka.srcAddr)

	// If no room in the original bucket, we put it in a bucket we just
	// freed up a space in.
	if len(a.addrNew[newBucket]) >= newBucketSize {
		newBucket = oldBucket
	}

	// replace with ka in list.
	ka.tried = true
	entry.Value = ka

	rmka.tried = false
	rmka.refs++

	// We don't touch a.nTried here since the number of tried stays the same
	// but we decemented new above, raise it again since we're putting
	// something back.
	a.nNew++

	rmkey := NetAddressKey(rmka.na)
	log.Tracef("Replacing %s with %s in tried", rmkey, addrKey)

	// We made sure there is space here just above.
	a.addrNew[newBucket][rmkey] = rmka
}

// SetServices replaces the service flags for a known address.
func (a *AddrManager) SetServices(addr *wire.NetAddressV2, services wire.ServiceFlag) {
	a.mtx.Lock()
	defer a.mtx.Unlock()

	ka := a.find(addr)
	if ka == nil {
		return
	}

	// Update the services if needed.
	if ka.na.Services != services {
		// ka.na is immutable, so replace it.
		naCopy := *ka.na
		naCopy.Services = services
		ka.mtx.Lock()
		ka.na = &naCopy
		ka.mtx.Unlock()
	}
}

// AddLocalAddress adds na to the list of known local addresses to advertise
// with the given priority.
func (a *AddrManager) AddLocalAddress(na *wire.NetAddressV2, priority AddressPriority) error {
	if na == nil || na.Addr == nil {
		return fmt.Errorf("missing local network address")
	}
	if !IsRoutable(na) {
		return fmt.Errorf(
			"address %s is not routable", na.Addr.String(),
		)
	}

	a.lamtx.Lock()
	defer a.lamtx.Unlock()

	key := NetAddressKey(na)
	la, ok := a.localAddresses[key]
	if !ok || la.score < priority {
		naCopy := *na
		if ok {
			la.na = &naCopy
			la.score = priority + 1
		} else {
			a.localAddresses[key] = &localAddress{
				na:    &naCopy,
				score: priority,
			}
		}
	}
	return nil
}

// SetMappedLocalAddress replaces the one gateway address advertised while
// a port mapping is active. Passing nil withdraws it without changing
// configured or interface addresses. Invalid replacements leave the
// existing address untouched and return false.
func (a *AddrManager) SetMappedLocalAddress(na *wire.NetAddressV2) bool {
	var next *wire.NetAddressV2
	if na != nil {
		if na.Addr == nil || na.Port == 0 || !IsRoutable(na) {
			return false
		}
		snapshot := *na
		next = &snapshot
	}
	a.lamtx.Lock()
	a.mappedAddress = next
	a.lamtx.Unlock()
	return true
}

// getReachabilityFrom returns the relative reachability of the provided local
// address to the provided remote address.
func getReachabilityFrom(localAddr, remoteAddr *wire.NetAddressV2) int {
	const (
		Unreachable = 0
		Default     = iota
		Teredo
		Ipv6Weak
		Ipv4
		Ipv6Strong
		Private
	)

	if !IsRoutable(remoteAddr) {
		return Unreachable
	}

	if remoteAddr.IsTorV3() {
		if localAddr.IsTorV3() {
			return Private
		}

		lna := localAddr.ToLegacy()
		if IsOnionCatTor(lna) {
			// Modern v3 clients should not be able to connect to
			// deprecated v2 hidden services.
			return Unreachable
		}

		if IsRoutable(localAddr) && IsIPv4(lna) {
			return Ipv4
		}

		return Default
	}

	// We can't be sure if the remote party can actually connect to this
	// address or not.
	if localAddr.IsTorV3() {
		return Default
	}

	// Convert the V2 addresses into legacy to access the network
	// functions.
	remoteLna := remoteAddr.ToLegacy()
	localLna := localAddr.ToLegacy()

	if IsOnionCatTor(remoteLna) {
		if IsOnionCatTor(localLna) {
			return Private
		}

		if IsRoutable(localAddr) && IsIPv4(localLna) {
			return Ipv4
		}

		return Default
	}

	// The onion address uses an IPv6 container for legacy encoding.
	// It does not provide a native or tunneled IPv6 route.
	if IsOnionCatTor(localLna) && !IsIPv4(remoteLna) {
		return Default
	}

	if IsRFC4380(remoteLna) {
		if !IsRoutable(localAddr) {
			return Default
		}

		if IsRFC4380(localLna) {
			return Teredo
		}

		if IsIPv4(localLna) {
			return Ipv4
		}

		return Ipv6Weak
	}

	if IsIPv4(remoteLna) {
		if IsRoutable(localAddr) && IsIPv4(localLna) {
			return Ipv4
		}
		return Unreachable
	}

	/* ipv6 */
	var tunnelled bool
	// Is our v6 is tunnelled?
	if IsRFC3964(localLna) || IsRFC6052(localLna) || IsRFC6145(localLna) {
		tunnelled = true
	}

	if !IsRoutable(localAddr) {
		return Default
	}

	if IsRFC4380(localLna) {
		return Teredo
	}

	if IsIPv4(localLna) {
		return Ipv4
	}

	if tunnelled {
		// only prioritise ipv6 if we aren't tunnelling it.
		return Ipv6Weak
	}

	return Ipv6Strong
}

// GetBestLocalAddress returns the most appropriate local address to use
// for the given remote address.
func (a *AddrManager) GetBestLocalAddress(remoteAddr *wire.NetAddressV2) *wire.NetAddressV2 {
	if remoteAddr == nil || remoteAddr.Addr == nil {
		return unspecifiedLocalAddress(net.IPv4zero)
	}
	a.lamtx.Lock()
	defer a.lamtx.Unlock()

	bestreach := 0
	var bestscore AddressPriority
	var bestAddress *wire.NetAddressV2
	if mapped := a.mappedAddress; mapped != nil {
		if reach := getReachabilityFrom(mapped, remoteAddr); reach > 0 {
			bestreach, bestscore, bestAddress = reach, UpnpPrio, mapped
		}
	}
	for _, la := range a.localAddresses {
		reach := getReachabilityFrom(la.na, remoteAddr)
		if reach == 0 {
			continue
		}
		if reach > bestreach ||
			(reach == bestreach && la.score > bestscore) {
			bestreach = reach
			bestscore = la.score
			bestAddress = la.na
		}
	}
	if bestAddress != nil {
		log.Debugf("Suggesting address %s:%d for %s:%d",
			bestAddress.Addr.String(), bestAddress.Port,
			remoteAddr.Addr.String(), remoteAddr.Port)
	} else {
		log.Debugf("No worthy address for %s:%d",
			remoteAddr.Addr.String(), remoteAddr.Port)

		// Send something unroutable if nothing suitable.
		var ip net.IP
		if remoteAddr.IsTorV3() {
			ip = net.IPv4zero
		} else {
			remoteLna := remoteAddr.ToLegacy()
			if !IsIPv4(remoteLna) && !IsOnionCatTor(remoteLna) {
				ip = net.IPv6zero
			} else {
				ip = net.IPv4zero
			}
		}
		return unspecifiedLocalAddress(ip)
	}

	result := *bestAddress
	return &result
}

func unspecifiedLocalAddress(ip net.IP) *wire.NetAddressV2 {
	services := wire.SFNodeNetwork | wire.SFNodeWitness | wire.SFNodeBloom
	return wire.NetAddressV2FromBytes(time.Now(), services, ip, 0)
}

// New returns a new bitcoin address manager.
// Use Start to begin processing asynchronous address updates.
func New(dataDir string, lookupFunc func(string) ([]net.IP, error)) *AddrManager {
	am := AddrManager{
		peersFile:      filepath.Join(dataDir, PeersFileName),
		lookupFunc:     lookupFunc,
		rand:           rand.New(rand.NewSource(time.Now().UnixNano())),
		quit:           make(chan struct{}),
		localAddresses: make(map[string]*localAddress),
		version:        serialisationVersion,
	}
	io.ReadFull(crand.Reader, am.key[:])
	am.initBuckets()
	return &am
}
