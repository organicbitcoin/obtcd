// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

// Package sharedutxo stores test outputs once, by creation height. Both
// the chain and the expiry reader use these records. All fields are fixed
// width except the original, length-delimited script. No script templates,
// prefix compression, varints, probabilistic membership or expiry eviction.
package sharedutxo

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

const (
	// Local storage bounds, independent of consensus rules.
	maxRows     = 131072
	maxPage     = 16 << 20
	maxRoutes   = 1 << 20
	prefixBits  = 20
	pageDomain  = byte(1)
	routeDomain = byte(2)
)

var (
	be = binary.BigEndian
)

// Coin carries the complete UTXO, including fields absent from the expiry root.
type Coin struct {
	Point    wire.OutPoint
	Height   int32
	Amount   int64
	Coinbase bool
	Script   []byte
}

func (c Coin) Equal(v Coin) bool {
	return c.Point == v.Point && c.Height == v.Height && c.Amount == v.Amount && c.Coinbase == v.Coinbase && bytes.Equal(c.Script, v.Script)
}

// Storage is lossless even for a historical fixture whose script policy
// differs from this node. The live writer and startup audit independently
// enforce this chain's unspendability rules.
func (c Coin) storable() bool {
	return c.Height > 0 && c.Amount >= 0 && c.Amount <= btcutil.MaxSatoshi && len(c.Script) <= txscript.MaxScriptSize
}

// Compare orders points by raw hash followed by numeric output index.
func Compare(a, b wire.OutPoint) int {
	if n := bytes.Compare(a.Hash[:], b.Hash[:]); n != 0 {
		return n
	}
	return cmp.Compare(a.Index, b.Index)
}

func key(n uint32) []byte { return be.AppendUint32(nil, n) }

func checksum(domain byte, k, payload []byte) [32]byte {
	h := sha256.New()
	h.Write([]byte{domain})
	h.Write(k)
	h.Write(payload)
	return [32]byte(h.Sum(nil))
}

func seal(domain byte, k, payload []byte) []byte {
	sum := checksum(domain, k, payload)
	return append(payload, sum[:]...)
}

func openPage(domain byte, k, raw []byte) ([]byte, error) {
	if len(k) != 4 || len(raw) <= sha256.Size || len(raw) > maxPage+sha256.Size {
		return nil, errors.New("invalid shared page size")
	}
	n := len(raw) - sha256.Size
	if checksum(domain, k, raw[:n]) != [32]byte(raw[n:]) {
		return nil, errors.New("shared page checksum mismatch")
	}
	return raw[:n], nil
}

// A hint narrows a lookup to candidate heights. A tag is never an identity.
// A matching pair of tag and height appears once even when several txids
// share it. Every candidate must be checked against the full hash and vout.
type route struct {
	Tag    uint16
	Height int32
}

func hint(h chainhash.Hash) (uint32, uint16) {
	return be.Uint32(h[:4]) >> (32 - prefixBits), be.Uint16(h[3:5])
}
func compareRoute(a, b route) int {
	if a.Tag != b.Tag {
		return cmp.Compare(a.Tag, b.Tag)
	}
	return cmp.Compare(a.Height, b.Height)
}

func encodeRoutes(prefix uint32, rows []route) ([]byte, error) {
	if prefix >= 1<<prefixBits || len(rows) == 0 || len(rows) > maxRoutes {
		return nil, errors.New("invalid shared route page")
	}
	p := make([]byte, 0, len(rows)*6+32)
	for i, r := range rows {
		if r.Height < 1 || i > 0 && compareRoute(rows[i-1], r) >= 0 {
			return nil, errors.New("invalid shared route order")
		}
		p = be.AppendUint16(p, r.Tag)
		p = be.AppendUint32(p, uint32(r.Height))
	}
	return seal(routeDomain, key(prefix), p), nil
}

func decodeRoutes(k, raw []byte) ([]route, error) {
	p, err := openPage(routeDomain, k, raw)
	if err != nil {
		return nil, err
	}
	if be.Uint32(k) >= 1<<prefixBits || len(p)%6 != 0 || len(p)/6 > maxRoutes {
		return nil, errors.New("invalid shared route length or prefix")
	}
	routes := make([]route, len(p)/6)
	for i := range routes {
		r := route{Tag: be.Uint16(p), Height: int32(be.Uint32(p[2:]))}
		if r.Height <= 0 || i > 0 && compareRoute(routes[i-1], r) >= 0 {
			return nil, errors.New("invalid shared lookup route")
		}
		routes[i] = r
		p = p[6:]
	}
	return routes, nil
}

type tables struct {
	coins, routes database.Bucket
	points        *pointCache
	version       *ReadVersion
}

// CreateTables is only for a new, empty test database. Never reuse a
// partially loaded table.
func CreateTables(tx database.Tx) error {
	for _, name := range [][]byte{coinsName, routesName} {
		if _, err := tx.Metadata().CreateBucket(name); err != nil {
			return err
		}
	}
	return nil
}

func openTables(tx database.Tx) (tables, error) {
	managed, _ := tx.(*transaction)
	if managed != nil {
		if existing := managed.tables.Load(); existing != nil && Version(tx) == existing.version {
			return *existing, nil
		}
	}
	t := tables{coins: tx.Metadata().Bucket(coinsName), routes: tx.Metadata().Bucket(routesName)}
	if t.coins == nil || t.routes == nil {
		return tables{}, errors.New("missing shared output tables")
	}
	if managed != nil {
		t.points = &managed.db.points
		t.version = Version(managed)
		// Bucket handles are scoped to just this read transaction.
		// A writer can delete and recreate a bucket under the same name.
		if t.version != nil {
			managed.tables.Store(&t)
		}
	}
	return t, nil
}

func (t tables) page(h int32, hash *chainhash.Hash) ([]Coin, error) {
	if hash != nil && t.points != nil {
		return t.points.read(t.coins, h, hash, t.version)
	}
	k := key(uint32(h))
	p := t.coins.Get(k)
	if p == nil {
		return nil, nil
	}
	return decodeCoins(k, p, t.coins.Get, hash)
}
func (t tables) paths(prefix uint32) ([]route, error) {
	k := key(prefix)
	p := t.routes.Get(k)
	if p == nil {
		return nil, nil
	}
	return decodeRoutes(k, p)
}

// Reuse a complete route only for point reads. CheckRoute and rewrites
// always consult the transaction's route table directly.
func (t tables) pointPaths(prefix uint32) ([]route, error) {
	if t.version == nil {
		return t.paths(prefix)
	}
	if row, ok := t.points.findRoute(t.version, prefix); ok {
		return []route{row}, nil
	}
	rows, err := t.paths(prefix)
	if err == nil && len(rows) == 1 {
		t.points.rememberRoute(t.version, prefix, rows[0])
	}
	return rows, err
}

// Lookup returns a coin with an owned script. With anyIndex it returns
// one output of the given txid, for old spend journal metadata.
func Lookup(tx database.Tx, op wire.OutPoint, anyIndex bool) (*Coin, error) {
	t, err := openTables(tx)
	if err != nil {
		return nil, err
	}
	return t.lookup(op, anyIndex)
}

func (t tables) lookup(op wire.OutPoint, anyIndex bool) (*Coin, error) {
	prefix, tag := hint(op.Hash)
	paths, err := t.pointPaths(prefix)
	if err != nil {
		return nil, err
	}
	if anyIndex {
		op.Index = 0
	}
	i, _ := slices.BinarySearchFunc(paths, route{Tag: tag}, compareRoute)
	var found *Coin
	for ; i < len(paths) && paths[i].Tag == tag; i++ {
		rows, err := t.page(paths[i].Height, &op.Hash)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			return nil, errors.New("missing shared lookup target")
		}
		j, ok := slices.BinarySearchFunc(rows, op, func(c Coin, o wire.OutPoint) int { return Compare(c.Point, o) })
		if !ok && (!anyIndex || j == len(rows) || rows[j].Point.Hash != op.Hash) {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("ambiguous shared outpoint %s", op)
		}
		c := rows[j]
		c.Script = bytes.Clone(c.Script)
		found = &c
	}
	return found, nil
}

// Scan visits complete heights, inclusive. Scripts are borrowed during
// the callback only. Stop by returning false.
func Scan(tx database.Tx, first, last int32, visit func(int32, []Coin) (bool, error)) error {
	t, err := openTables(tx)
	if err != nil {
		return err
	}
	if last < 1 || first > last {
		return nil
	}
	cur, err := ffldb.NewSharedCursor(t.coins)
	if err != nil {
		return err
	}
	defer cur.Release()
	for ok := cur.Seek(key(uint32(max(first, 1)))); ok; ok = cur.Next() {
		k := cur.Key()
		if len(k) != 4 || be.Uint32(k) > math.MaxInt32 {
			return errors.New("invalid shared page key")
		}
		h := int32(be.Uint32(k))
		if h > last {
			break
		}
		rows, _, err := cursorHeight(cur)
		if err != nil {
			return err
		}
		more, err := visit(h, rows)
		if err != nil || !more {
			return err
		}
	}
	return nil
}

// CheckRoute checks a coin just decoded from its authoritative height
// page. Candidate scans need not decode the same large page per output.
func CheckRoute(tx database.Tx, c *Coin) error {
	t, err := openTables(tx)
	if err != nil {
		return err
	}
	prefix, tag := hint(c.Point.Hash)
	routes, err := t.paths(prefix)
	if err != nil {
		return err
	}
	if _, ok := slices.BinarySearchFunc(routes, route{tag, c.Height}, compareRoute); !ok {
		return errors.New("shared coin has no lookup route")
	}
	return nil
}
