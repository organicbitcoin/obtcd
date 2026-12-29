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

// pointKey selects a routing page without discarding any outpoint identity
// bits.
func pointKey(op wire.OutPoint) uint64 {
	return uint64(binary.BigEndian.Uint32(op.Hash[:4]) >> (32 - prefixBits))
}

// key returns the appropriate directory key for the table.
func (t table) key(r Row) uint64 {
	if t == byPoint {
		return pointKey(r.OutPoint)
	}
	return r.ExpiryKey
}

// comparePoint orders raw txid bytes first, then the numeric output index.
func comparePoint(a, b Row) int {
	if c := bytes.Compare(a.OutPoint.Hash[:], b.OutPoint.Hash[:]); c != 0 {
		return c
	}
	return cmp.Compare(a.OutPoint.Index, b.OutPoint.Index)
}

// canonical uses the existing commitment encoding for the first 44 bytes. The
// last eight bytes bind the amount in sort checksums and row digests.
func canonical(r Row) [rowSize]byte {
	var b [rowSize]byte
	copy(b[:], r.OutPoint.Hash[:])
	binary.LittleEndian.PutUint32(b[32:], r.OutPoint.Index)
	binary.BigEndian.PutUint64(b[36:], r.ExpiryKey)
	binary.BigEndian.PutUint64(b[44:], uint64(r.Amount))
	return b
}

// unpackRow reads one complete fixed-width record from a size-checked buffer.
func unpackRow(b []byte) Row {
	var r Row
	copy(r.OutPoint.Hash[:], b[:32])
	r.OutPoint.Index = binary.LittleEndian.Uint32(b[32:])
	r.ExpiryKey = binary.BigEndian.Uint64(b[36:])
	r.Amount = int64(binary.BigEndian.Uint64(b[44:]))
	return r
}

// checkedPage rejects any codec change that alters even one field, including
// the amount.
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

// validRow checks the amount and expiry range relative to the selected
// network and height.
func validRow(r Row, window, highest uint64) bool {
	return r.Amount >= 0 && r.Amount <= btcutil.MaxSatoshi &&
		r.ExpiryKey > window && r.ExpiryKey <= highest
}

// encodePage stores the exact shared byte count with the preceding txid in
// the low six bits of the vout tag. The first hash of each page is
// independent. Both page types use raw outpoint order.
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

// popVarint consumes one minimally encoded, unsigned integer.
func popVarint(p *[]byte) (uint64, error) {
	n, k := binary.Uvarint(*p)
	if k <= 0 || (k > 1 && (*p)[k-1] == 0) {
		return 0, errors.New("bad packed integer")
	}
	*p = (*p)[k:]
	return n, nil
}

// decodePage checks bounds, canonical encoding, page membership and strict
// ordering before returning rows.
func decodePage(t table, key uint64, count uint32, buf []byte, window, highest uint64) ([]Row, error) {
	rows, err := decodePacked(t, key, count, buf)
	if err != nil {
		return nil, err
	}
	for i, r := range rows {
		if !validRow(r, window, highest) || t.key(r) != key || i > 0 && comparePoint(rows[i-1], r) >= 0 {
			return nil, fmt.Errorf("misplaced, invalid or duplicate row in page %d", key)
		}
	}
	return rows, nil
}

// decodePacked handles the shared row encoding. A page must also pass its
// key and order checks. A temporary sort chunk instead has an independent
// digest of the original full rows and can span many keys.
func decodePacked(t table, key uint64, count uint32, buf []byte) ([]Row, error) {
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
	}
	if len(buf) != 0 {
		return nil, errors.New("trailing bytes in compact page")
	}
	return rows, nil
}
