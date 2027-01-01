// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package sharedutxo

import (
	"bytes"
	"cmp"
	"errors"
	"slices"
)

// Many transactions have exactly one remaining output. Group those rows
// by (vout, script length, coinbase) within the same height and shard.
// The column values are stored once per group. Every row still contains
// its complete txid, amount and unmodified script. No script is inferred
// from its length. Multiple outputs of a transaction share one full txid.
type layout struct {
	index uint32
	size  uint16
	flag  byte
}

func flag(c Coin) byte {
	if c.Coinbase {
		return 1
	}
	return 0
}

func columns(c Coin) layout {
	return layout{c.Point.Index, uint16(len(c.Script)), flag(c)}
}

func compareLayout(a, b layout) int {
	return cmp.Or(cmp.Compare(a.index, b.index), cmp.Compare(a.size, b.size), cmp.Compare(a.flag, b.flag))
}

// encodeRows expects validated rows in full outpoint order. Store the
// multi-output groups first, followed by the fixed-width row groups.
func encodeRows(rows []Coin) []byte {
	data := make([]byte, 4, len(rows)*72)
	var multi uint32
	solo := make([]int, 0, len(rows))
	for i := 0; i < len(rows); {
		c := rows[i]
		j := i + 1
		for j < len(rows) && rows[j].Point.Hash == c.Point.Hash {
			j++
		}
		if j-i == 1 {
			solo = append(solo, i)
			i++
			continue
		}
		multi++
		data = append(data, c.Point.Hash[:]...)
		data = append(data, flag(c))
		data = be.AppendUint32(data, uint32(j-i))
		for ; i < j; i++ {
			r := rows[i]
			data = be.AppendUint32(data, r.Point.Index)
			data = be.AppendUint64(data, uint64(r.Amount))
			data = be.AppendUint16(data, uint16(len(r.Script)))
			data = append(data, r.Script...)
		}
	}
	be.PutUint32(data, multi)
	slices.SortFunc(solo, func(i, j int) int {
		return cmp.Or(compareLayout(columns(rows[i]), columns(rows[j])), cmp.Compare(i, j))
	})
	for i := 0; i < len(solo); {
		l := columns(rows[solo[i]])
		j := i + 1
		for j < len(solo) && columns(rows[solo[j]]) == l {
			j++
		}
		data = be.AppendUint32(data, l.index)
		data = be.AppendUint16(data, l.size)
		data = append(data, l.flag)
		data = be.AppendUint32(data, uint32(j-i))
		for ; i < j; i++ {
			c := rows[solo[i]]
			data = append(data, c.Point.Hash[:]...)
			data = be.AppendUint64(data, uint64(c.Amount))
			data = append(data, c.Script...)
		}
	}
	return data
}

var errRows = errors.New("invalid or noncanonical shared row group")

// decodeRows borrows the exact scripts from one authenticated shard.
// Validate lengths and counts before slicing or allocating. Restore full
// outpoint order and reject a txid split across different layouts.
func decodeRows(height int32, data []byte) ([]Coin, error) {
	if len(data) < 4 || len(data) > maxPage {
		return nil, errRows
	}
	multi := be.Uint32(data)
	data = data[4:]
	rows := make([]Coin, 0, min(len(data)/62, maxRows))
	groups := int(multi)
	for i := uint32(0); i < multi; i++ {
		if len(data) < 37 || data[32] > 1 {
			return nil, errRows
		}
		n := be.Uint32(data[33:])
		if n < 2 || n > uint32(maxRows-len(rows)) {
			return nil, errRows
		}
		c := Coin{Height: height, Coinbase: data[32] == 1}
		copy(c.Point.Hash[:], data[:32])
		if len(rows) > 0 && bytes.Compare(rows[len(rows)-1].Point.Hash[:], c.Point.Hash[:]) >= 0 {
			return nil, errRows
		}
		data = data[37:]
		for j := uint32(0); j < n; j++ {
			if len(data) < 14 {
				return nil, errRows
			}
			vout := be.Uint32(data)
			end := 14 + int(be.Uint16(data[12:]))
			if end > len(data) || j != 0 && vout <= c.Point.Index {
				return nil, errRows
			}
			c.Point.Index = vout
			c.Amount = int64(be.Uint64(data[4:]))
			c.Script = data[14:end:end]
			if !c.storable() {
				return nil, errRows
			}
			rows = append(rows, c)
			data = data[end:]
		}
	}
	// Each multi-output run and each solo layout is already checked for
	// strictly increasing txids (and vouts within a transaction). A merge
	// is needed only if a second such run exists.
	var prev layout
	needsSort := false
	for first := true; len(data) > 0; first = false {
		if len(rows) != 0 {
			needsSort = true
		}
		if len(data) < 11 {
			return nil, errRows
		}
		l := layout{be.Uint32(data), be.Uint16(data[4:]), data[6]}
		n := be.Uint32(data[7:])
		data = data[11:]
		width := 40 + int(l.size)
		if l.flag > 1 || !first && compareLayout(prev, l) >= 0 || n == 0 ||
			n > uint32(maxRows-len(rows)) || n > uint32(len(data)/width) {
			return nil, errRows
		}
		prev = l
		groups += int(n)
		for j := uint32(0); j < n; j++ {
			c := Coin{Height: height, Coinbase: l.flag == 1, Amount: int64(be.Uint64(data[32:])), Script: data[40:width:width]}
			c.Point.Index = l.index
			copy(c.Point.Hash[:], data[:32])
			if !c.storable() || j > 0 && bytes.Compare(rows[len(rows)-1].Point.Hash[:], c.Point.Hash[:]) >= 0 {
				return nil, errRows
			}
			rows = append(rows, c)
			data = data[width:]
		}
	}
	if len(rows) == 0 {
		return nil, errRows
	}
	if needsSort {
		slices.SortFunc(rows, compareCoins)
	}
	if countTransactions(rows) != groups {
		return nil, errRows
	}
	return rows, nil
}

func compareCoins(a, b Coin) int { return Compare(a.Point, b.Point) }

func countTransactions(rows []Coin) int {
	n := 0
	for i := range rows {
		if i == 0 || rows[i].Point.Hash != rows[i-1].Point.Hash {
			n++
		}
	}
	return n
}
