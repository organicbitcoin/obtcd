// Copyright (c) 2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package connmgr

import (
	"fmt"
	mrand "math/rand"
	"net"
	"net/netip"
	"strconv"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
)

const (
	// These constants are used by the DNS seed code to pick a random last
	// seen time.
	secondsIn3Days int32 = 24 * 60 * 60 * 3
	secondsIn4Days int32 = 24 * 60 * 60 * 4
)

// OnSeed is the signature of the callback function which is invoked when DNS
// seeding is successful.
type OnSeed func(addrs []*wire.NetAddressV2)

// LookupFunc is the signature of the DNS lookup function.
type LookupFunc func(string) ([]net.IP, error)

// SeedFromDNS uses DNS seeding to populate the address manager with peers.
// Each successful seed invokes seedFn asynchronously with at least one
// address. The caller can reuse chainParams once this function returns.
func SeedFromDNS(chainParams *chaincfg.Params, reqServices wire.ServiceFlag,
	lookupFn LookupFunc, seedFn OnSeed) {

	if lookupFn == nil || seedFn == nil {
		return
	}
	hosts, port := seedTargets(chainParams, reqServices)
	for _, host := range hosts {
		go lookupSeed(host, port, lookupFn, seedFn)
	}
}

// seedTargets snapshots the network settings before any lookup can run.
func seedTargets(chainParams *chaincfg.Params, reqServices wire.ServiceFlag) ([]string, uint16) {
	if chainParams == nil {
		return nil, 0
	}
	port, err := strconv.ParseUint(chainParams.DefaultPort, 10, 16)
	if err != nil || port == 0 {
		log.Warnf("Skipping DNS seeds with invalid default port %q", chainParams.DefaultPort)
		return nil, 0
	}

	hosts := make([]string, 0, len(chainParams.DNSSeeds))
	for _, seed := range chainParams.DNSSeeds {
		host := seed.Host
		if host == "" {
			continue
		}
		if seed.HasFiltering && reqServices != wire.SFNodeNetwork {
			host = fmt.Sprintf("x%x.%s", uint64(reqServices), host)
		}
		hosts = append(hosts, host)
	}
	return hosts, uint16(port)
}

// lookupSeed normalizes the resolver's IPv4 representations before
// deduplicating. Keep the order of the first occurrence of each address.
func lookupSeed(host string, port uint16, lookupFn LookupFunc, seedFn OnSeed) {
	ips, err := lookupFn(host)
	if err != nil {
		log.Infof("DNS discovery failed on seed %s: %v", host, err)
		return
	}

	now := time.Now()
	seen := make(map[netip.Addr]struct{}, len(ips))
	addresses := make([]*wire.NetAddressV2, 0, len(ips))
	for _, ip := range ips {
		addr, ok := netip.AddrFromSlice(ip)
		if !ok {
			continue
		}
		addr = addr.Unmap()
		if _, ok := seen[addr]; ok {
			continue
		}
		seen[addr] = struct{}{}

		// Match the existing last-seen range of three to seven days ago.
		age := secondsIn3Days + mrand.Int31n(secondsIn4Days)
		addresses = append(addresses, wire.NetAddressV2FromBytes(
			now.Add(-time.Second*time.Duration(age)), 0, addr.AsSlice(), port,
		))
	}

	log.Infof("%d addresses found from DNS seed %s", len(addresses), host)
	if len(addresses) != 0 {
		seedFn(addresses)
	}
}
