// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package sharedutxo

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"math/bits"
	"slices"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/database/ffldb"
)

// The directory key is a full creation height. Small heights store
// their rows inline. Larger heights use independent hash ranges. Each
// child key appends a uint32 range number to the height. The directory
// records the SHA256 of each nonempty child (and zero for empty ranges).
// Only changed children and their directory are rewritten on a spend.
type encodedHeight struct {
	root  []byte
	parts [][]byte
}

const maxParts = 256
const childDomain = byte(3)

// Choose the number of hash ranges from the live output count. A
// transaction with many outputs contributes its real row count here
// but still occupies a single range and stores its hash only once.
const splitOutputs = 64

func partCount(outputs int) int {
	return min(maxParts, 1<<bits.Len(uint(outputs/splitOutputs)))
}

func partIndex(h chainhash.Hash, n int) int { return int(h[0]) * n / 256 }

func childKey(k []byte, i int) []byte {
	return be.AppendUint32(k[:len(k):len(k)], uint32(i))
}

func encodeCoins(h int32, rows []Coin) (encodedHeight, error) {
	var zero encodedHeight
	if h < 1 || len(rows) == 0 || len(rows) > maxRows {
		return zero, errRows
	}
	size := 0
	for i := range rows {
		c := &rows[i]
		if !c.storable() || c.Height != h {
			return zero, errRows
		}
		if i != 0 {
			prev := &rows[i-1]
			if Compare(prev.Point, c.Point) >= 0 || prev.Point.Hash == c.Point.Hash && prev.Coinbase != c.Coinbase {
				return zero, errRows
			}
		}
		size += len(c.Script)
		if size > maxPage {
			return zero, errRows
		}
	}
	n := partCount(len(rows))
	k := key(uint32(h))
	dir := be.AppendUint32(nil, uint32(n))
	if n == 1 {
		data := append(dir, encodeRows(rows)...)
		if len(data) > maxPage {
			return zero, errRows
		}
		return encodedHeight{root: seal(pageDomain, k, data)}, nil
	}
	parts := make([][]byte, n)
	total := 4 + n*sha256.Size
	for i := range n {
		j := 0
		for j < len(rows) && partIndex(rows[j].Point.Hash, n) == i {
			j++
		}
		var hash [32]byte
		if j > 0 {
			parts[i] = encodeRows(rows[:j])
			total += len(parts[i])
			if total > maxPage {
				return zero, errRows
			}
			hash = checksum(childDomain, childKey(k, i), parts[i])
			rows = rows[j:]
		}
		dir = append(dir, hash[:]...)
	}
	return encodedHeight{root: seal(pageDomain, k, dir), parts: parts}, nil
}

// A point read may select just its shard. Writers and full scans validate
// all the ranges and the unique partition implied by the live output count.
func decodeCoins(k, raw []byte, get func([]byte) []byte, target *chainhash.Hash) ([]Coin, error) {
	data, err := openPage(pageDomain, k, raw)
	if err != nil {
		return nil, err
	}
	h := int32(be.Uint32(k))
	if h < 1 || len(data) < 4 {
		return nil, errRows
	}
	n := int(be.Uint32(data))
	if n < 1 || n > maxParts || n&(n-1) != 0 {
		return nil, errRows
	}
	if n == 1 {
		rows, err := decodeRows(h, data[4:])
		if err != nil || partCount(len(rows)) != 1 {
			return nil, errRows
		}
		return rows, nil
	}
	if len(data) != 4+n*sha256.Size {
		return nil, errRows
	}
	sum, count := len(data), 0
	var ranges [][]Coin
	lo, hi := 0, n
	if target == nil {
		ranges = make([][]Coin, 0, n)
	} else {
		lo = partIndex(*target, n)
		hi = lo + 1
	}
	for i := lo; i < hi; i++ {
		want := [32]byte(data[4+i*sha256.Size:])
		if want == ([32]byte{}) {
			continue
		}
		child := childKey(k, i)
		v := get(child)
		if len(v) == 0 || len(v) > maxPage-sum || checksum(childDomain, child, v) != want {
			return nil, errors.New("missing or inconsistent shared shard")
		}
		sum += len(v)
		part, err := decodeRows(h, v)
		if err != nil || len(part) > maxRows-count || partIndex(part[0].Point.Hash, n) != i || partIndex(part[len(part)-1].Point.Hash, n) != i {
			return nil, errRows
		}
		if target != nil {
			return part, nil
		}
		ranges = append(ranges, part)
		count += len(part)
	}
	if target == nil && partCount(count) != n {
		return nil, errRows
	}
	// Avoid repeatedly allocating and copying an entire dense height as
	// more shards arrive. The row bound was checked before concatenation.
	if len(ranges) == 1 {
		return ranges[0], nil
	}
	return slices.Concat(ranges...), nil
}

// Consume children alongside the root so full scans also reject surplus
// or orphaned records. Cursor-backed key/value buffers can be reused by Next.
func cursorHeight(cur *ffldb.SharedCursor) ([]Coin, [32]byte, error) {
	k := bytes.Clone(cur.Key())
	v := bytes.Clone(cur.Value())
	rows, err := decodeCoins(k, v, func(want []byte) []byte {
		if !cur.Next() || !bytes.Equal(cur.Key(), want) {
			return nil
		}
		return bytes.Clone(cur.Value())
	}, nil)
	if err != nil {
		return nil, [32]byte{}, err
	}
	return rows, [32]byte(v[len(v)-32:]), nil
}

func (next encodedHeight) store(bucket database.Bucket, k, old []byte, set PageSet) error {
	// old was fully decoded in this transaction. Keep a private copy
	// because database reads may be invalidated by a later write.
	old = bytes.Clone(old)
	var count int
	if old != nil && be.Uint32(old) > 1 {
		count = int(be.Uint32(old))
	}
	for i := 0; i < max(count, len(next.parts)); i++ {
		var before, after [32]byte
		if i < count {
			before = [32]byte(old[4+i*32:])
		}
		if i < len(next.parts) {
			after = [32]byte(next.root[4+i*32:])
		}
		if before == after {
			continue
		}
		child := childKey(k, i)
		if after == ([32]byte{}) {
			if err := bucket.Delete(child); err != nil {
				return err
			}
		} else {
			if before == ([32]byte{}) && bucket.Get(child) != nil {
				return errors.New("unexpected shared shard")
			}
			if err := bucket.Put(child, next.parts[i]); err != nil {
				return err
			}
		}
	}
	return replace(bucket, k, old, next.root, set)
}
