// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

// Package compact experiments with immutable expiry index snapshots. It is
// independent of the node's writable index and has no in-place upgrade path.
package compact

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
)

// A prefix just selects a page. Both tables retain every bit of every
// outpoint. Neither a prefix collision nor a shared txid aliases two coins.
const (
	prefixBits  = 20
	maxPoints   = 1 << prefixBits
	maxPageRows = 1 << 17
	rowSize     = 52
	// A tag (38 bits), full hash, amount (51 bits), expiry (64 bits).
	maxEncodedRow = 6 + 32 + 8 + 10
)

// Row contains all the fields needed by both v6 query orders.
type Row = blockchain.ReapPrefixCandidate

type table byte

const (
	byPoint table = iota
	byExpiry
)

func pointKey(op wire.OutPoint) uint64 {
	return uint64(binary.BigEndian.Uint32(op.Hash[:4]) >> (32 - prefixBits))
}

func (t table) key(r Row) uint64 {
	if t == byPoint {
		return pointKey(r.OutPoint)
	}
	return r.ExpiryKey
}

func comparePoint(a, b Row) int {
	if c := bytes.Compare(a.OutPoint.Hash[:], b.OutPoint.Hash[:]); c != 0 {
		return c
	}
	return cmp.Compare(a.OutPoint.Index, b.OutPoint.Index)
}

// The first 44 bytes use the existing expiry commitment encoding. Include
// the amount separately in scratch files and in the full row audit.
func canonical(r Row) [rowSize]byte {
	var b [rowSize]byte
	copy(b[:], r.OutPoint.Hash[:])
	binary.LittleEndian.PutUint32(b[32:], r.OutPoint.Index)
	binary.BigEndian.PutUint64(b[36:], r.ExpiryKey)
	binary.BigEndian.PutUint64(b[44:], uint64(r.Amount))
	return b
}

func unpackRow(b []byte) Row {
	var r Row
	copy(r.OutPoint.Hash[:], b[:32])
	r.OutPoint.Index = binary.LittleEndian.Uint32(b[32:])
	r.ExpiryKey = binary.BigEndian.Uint64(b[36:])
	r.Amount = int64(binary.BigEndian.Uint64(b[44:]))
	return r
}

// Reject a codec change that alters even one field, including the amount.
func checkedPage(t table, k uint64, rows []Row, window uint64, height int32) (page, []byte, error) {
	if len(rows) == 0 || len(rows) > maxPageRows {
		return page{}, nil, errors.New("invalid compact page count")
	}
	raw := encodePage(t, rows)
	count := uint32(len(rows))
	decoded, err := decodePage(t, k, count, raw, window, window+uint64(height))
	if err != nil {
		return page{}, nil, err
	}
	if !slices.Equal(decoded, rows) {
		return page{}, nil, errors.New("lossy compact page")
	}
	return page{key: k, count: count, size: uint32(len(raw)), sum: sha256.Sum256(raw)}, raw, nil
}

func validRow(r Row, window, highest uint64) bool {
	return r.Amount >= 0 && r.Amount <= btcutil.MaxSatoshi &&
		r.ExpiryKey > window && r.ExpiryKey <= highest
}

// Store the exact shared byte count with the preceding txid in the low six
// bits of the vout tag. The first hash of each page is independent. Packed
// rows are in raw outpoint order even on expiry pages. The two query orders
// are derived from a single height at a time.
func encodePage(t table, rows []Row) []byte {
	buf := make([]byte, 0, len(rows)*40)
	for i, r := range rows {
		common := 0
		if i > 0 {
			prev := &rows[i-1].OutPoint.Hash
			for common < len(prev) && prev[common] == r.OutPoint.Hash[common] {
				common++
			}
		}
		buf = binary.AppendUvarint(buf, uint64(r.OutPoint.Index)<<6|uint64(common))
		buf = append(buf, r.OutPoint.Hash[common:]...)
		buf = binary.AppendUvarint(buf, uint64(r.Amount))
		if t == byPoint {
			buf = binary.AppendUvarint(buf, r.ExpiryKey)
		}
	}
	return buf
}

func popVarint(p *[]byte) (uint64, error) {
	n, k := binary.Uvarint(*p)
	if k <= 0 || (k > 1 && (*p)[k-1] == 0) {
		return 0, errors.New("bad packed integer")
	}
	*p = (*p)[k:]
	return n, nil
}

func decodePage(t table, key uint64, count uint32, buf []byte, window, highest uint64) ([]Row, error) {
	if count == 0 || count > maxPageRows || len(buf) < int(count)*2+32 || len(buf) > int(count)*maxEncodedRow {
		return nil, errors.New("invalid compact page size")
	}
	rows := make([]Row, count)
	for i := range rows {
		tag, err := popVarint(&buf)
		if err != nil || tag>>6 > math.MaxUint32 {
			return nil, errors.New("invalid output index")
		}
		r := &rows[i]
		r.OutPoint.Index = uint32(tag >> 6)
		common := int(tag & 63)
		hash := &r.OutPoint.Hash
		if common > len(hash) || len(buf) < len(hash)-common || i == 0 && common != 0 {
			return nil, errors.New("invalid shared txid prefix")
		}
		if i > 0 {
			prev := &rows[i-1].OutPoint.Hash
			if common < len(hash) && buf[0] == prev[common] {
				return nil, errors.New("noncanonical shared prefix")
			}
			copy(hash[:common], prev[:common])
		}
		copy(hash[common:], buf[:len(hash)-common])
		buf = buf[len(hash)-common:]
		amount, err := popVarint(&buf)
		if err != nil || amount > btcutil.MaxSatoshi {
			return nil, errors.New("invalid packed amount")
		}
		r.Amount = int64(amount)
		r.ExpiryKey = key
		if t == byPoint {
			r.ExpiryKey, err = popVarint(&buf)
			if err != nil {
				return nil, err
			}
		}
		if !validRow(*r, window, highest) || t.key(*r) != key || i > 0 && comparePoint(rows[i-1], *r) >= 0 {
			return nil, fmt.Errorf("misplaced, invalid or duplicate row in page %d", key)
		}
	}
	if len(buf) != 0 {
		return nil, errors.New("trailing bytes in compact page")
	}
	return rows, nil
}
