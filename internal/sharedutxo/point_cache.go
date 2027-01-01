// Copyright (c) 2027 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package sharedutxo

import (
	"bytes"
	"crypto/sha256"
	"sync"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
)

// Only point reads may borrow these immutable rows. Full scans, audits and
// rewrites decode their own complete heights. A hit still requires a route
// and comparison of the full outpoint. Returned scripts are cloned by
// tables.lookup before leaving the package.
type cachedPart struct {
	version     *ReadVersion
	root, child []byte
	rows        []Coin
}

type cachedHeight struct {
	n     int
	parts map[int]*cachedPart
}

type pointCache struct {
	mu      sync.Mutex
	heights map[int32]cachedHeight
	used    int
	routes  []singleRoute
}

const pointBudget = 16 << 20

// Each slot represents a complete, single-entry route page in just one
// snapshot. Never infer absence or exclude a collision from a cache miss.
// The table is lazy and fixed-size (1.5 MiB on 64-bit platforms).
type singleRoute struct {
	version *ReadVersion
	prefix  uint32
	row     route
}

const routeSlots = 1 << 16

func (p *pointCache) findRoute(version *ReadVersion, prefix uint32) (route, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if version == nil || p.routes == nil {
		return route{}, false
	}
	r := p.routes[prefix%routeSlots]
	return r.row, r.version == version && r.prefix == prefix
}

func (p *pointCache) rememberRoute(version *ReadVersion, prefix uint32, row route) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.routes == nil {
		p.routes = make([]singleRoute, routeSlots)
	}
	p.routes[prefix%routeSlots] = singleRoute{version, prefix, row}
}

func (p *pointCache) find(h int32, hash *chainhash.Hash) *cachedPart {
	p.mu.Lock()
	defer p.mu.Unlock()
	group := p.heights[h]
	return group.parts[partIndex(*hash, group.n)]
}

func (part *cachedPart) charge() int {
	// Conservative charge includes the private buffers, row backing
	// array, and per-entry map overhead. Do not retain oversized entries.
	return 512 + cap(part.root) + cap(part.child) + 96*cap(part.rows)
}

func (p *pointCache) remember(h int32, part *cachedPart) {
	charge := part.charge()
	if charge > pointBudget {
		return
	}
	n := int(be.Uint32(part.root))
	idx := partIndex(part.rows[0].Point.Hash, n)
	p.mu.Lock()
	defer p.mu.Unlock()
	group := p.heights[h]
	if old := group.parts[idx]; old != nil && group.n == n {
		p.used -= old.charge()
	}
	if p.heights == nil || p.used+charge > pointBudget {
		p.heights = make(map[int32]cachedHeight)
		p.used = 0
		group = cachedHeight{}
	}
	if group.n != n {
		group = cachedHeight{n: n, parts: make(map[int]*cachedPart)}
		p.heights[h] = group
	}
	group.parts[idx] = part
	p.used += charge
}

func (p *pointCache) read(bucket database.Bucket, h int32, hash *chainhash.Hash, version *ReadVersion) ([]Coin, error) {
	hit := p.find(h, hash)
	if hit != nil && version != nil && hit.version == version {
		return hit.rows, nil
	}
	k := key(uint32(h))
	raw := bucket.Get(k)
	if raw == nil {
		return nil, nil
	}
	if len(raw) > maxPage+sha256.Size {
		return nil, errRows
	}
	// A writer may have already changed this page (including inside a
	// prospective reorg). Across snapshots require byte-for-byte equality
	// with the entire authenticated directory and the selected shard.
	if hit != nil && bytes.Equal(hit.root, raw) {
		n := int(be.Uint32(raw))
		if n == 1 || bytes.Equal(hit.child, bucket.Get(childKey(k, partIndex(*hash, n)))) {
			if version != nil {
				current := *hit
				current.version = version
				p.remember(h, &current)
			}
			return hit.rows, nil
		}
	}
	part := &cachedPart{version: version, root: bytes.Clone(raw)}
	rows, err := decodeCoins(k, part.root, func(child []byte) []byte {
		value := bucket.Get(child)
		if len(value) > maxPage {
			return nil
		}
		part.child = bytes.Clone(value)
		return part.child
	}, hash)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	part.rows = rows
	p.remember(h, part)
	return rows, nil
}
