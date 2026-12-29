// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// TestStrictEncoding covers boundary values, truncation and noncanonical
// records.
func TestStrictEncoding(t *testing.T) {
	rows := []Row{{OutPoint: wire.OutPoint{Index: 0}, Amount: 0, ExpiryKey: 145},
		{OutPoint: wire.OutPoint{Index: math.MaxUint32}, Amount: btcutil.MaxSatoshi, ExpiryKey: 145}}
	for _, kind := range []table{byExpiry, byPoint} {
		buf := encodePage(kind, rows)
		key := kind.key(rows[0])
		decoded, err := decodePage(kind, key, 2, buf, 144, 645)
		require.NoError(t, err)
		require.Equal(t, rows, decoded)
		for n := 0; n < len(buf); n++ {
			_, err := decodePage(kind, key, 2, buf[:n], 144, 645)
			require.Error(t, err)
		}
		_, err = decodePage(kind, key, 2, append(buf, 0), 144, 645)
		require.Error(t, err)
		_, err = decodePage(kind, key, 2, encodePage(kind, []Row{rows[1], rows[0]}), 144, 645)
		require.Error(t, err)
	}
	// Malformed rows that still fit in a valid page size.
	first := encodePage(byExpiry, rows[:1])
	for _, raw := range [][]byte{
		append([]byte{0x80, 0}, first[1:]...),
		append([]byte{33}, first[1:]...),
		append(binary.AppendUvarint(nil, uint64(1)<<38), first[1:]...),
		binary.AppendUvarint(bytes.Clone(first[:33]), btcutil.MaxSatoshi+1),
		append(bytes.Clone(first[:33]), 0x80),
	} {
		_, err := decodePage(byExpiry, 145, 1, raw, 144, 500)
		require.Error(t, err)
	}
	_, err := decodePage(byPoint, 0, 1, append(first, 0x80), 144, 500)
	require.Error(t, err)
	_, err = decodePage(byExpiry, 145, 2, append(bytes.Clone(first), first...), 144, 500)
	require.Error(t, err)
}

// FuzzCompactPages requires every accepted page to round-trip byte for byte.
func FuzzCompactPages(f *testing.F) {
	for _, kind := range []table{byPoint, byExpiry} {
		row := Row{ExpiryKey: 145, Amount: 100}
		other := row
		other.OutPoint.Hash[31] = 0xff
		f.Add(byte(kind), uint8(2), encodePage(kind, []Row{row, other}))
		f.Add(byte(kind), uint8(1), encodePage(kind, []Row{row}))
	}
	f.Add(uint8(0), uint8(2), []byte{0xff})
	f.Fuzz(func(t *testing.T, k, n uint8, b []byte) {
		kind := table(k % 2)
		key := kind.key(Row{ExpiryKey: 145})
		rows, err := decodePage(kind, key, uint32(n), b, 144, 644)
		if err != nil {
			return
		}
		if len(rows) != int(n) || !bytes.Equal(b, encodePage(kind, rows)) {
			t.Fatal("accepted a noncanonical compact page")
		}
	})
}
