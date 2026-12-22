// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package wire

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"testing"
	"testing/iotest"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

func TestCommittedFilterStreams(t *testing.T) {
	stop := chainhash.Hash{0: 2, 31: 3}
	prev := chainhash.Hash{0: 4, 31: 5}
	a, b := chainhash.Hash{0: 6, 31: 7}, chainhash.Hash{0: 8, 31: 9}
	first := uint32(0x04030201)
	kind := FilterType(1)
	base := []byte{byte(kind)}
	request := bytes.Join([][]byte{base, {1, 2, 3, 4}, stop[:]}, nil)
	checkpoint := NewMsgCFCheckpt(kind, &stop, 2)
	require.NoError(t, checkpoint.AddCFHeader(&a))
	require.NoError(t, checkpoint.AddCFHeader(&b))
	require.Error(t, checkpoint.AddCFHeader(&prev))
	headers := NewMsgCFHeaders()
	headers.FilterType, headers.StopHash, headers.PrevFilterHeader = kind, stop, prev
	require.NoError(t, headers.AddCFHash(&a))
	require.NoError(t, headers.AddCFHash(&b))
	for _, tc := range []struct {
		in, receiver Message
		payload      []byte
	}{
		{NewMsgGetCFCheckpt(kind, &stop), NewMsgGetCFCheckpt(0, &a), bytes.Join([][]byte{base, stop[:]}, nil)},
		{NewMsgGetCFHeaders(kind, first, &stop), NewMsgGetCFHeaders(0, 12, &a), request},
		{NewMsgGetCFilters(kind, first, &stop), NewMsgGetCFilters(0, 12, &a), request},
		{NewMsgCFilter(kind, &stop, []byte{11, 12, 13}), NewMsgCFilter(0, &a, []byte{42}), bytes.Join([][]byte{base, stop[:], {3, 11, 12, 13}}, nil)},
		{headers, &MsgCFHeaders{StopHash: a, PrevFilterHeader: b, FilterHashes: []*chainhash.Hash{&prev}}, bytes.Join([][]byte{base, stop[:], prev[:], {2}, a[:], b[:]}, nil)},
		{checkpoint, &MsgCFCheckpt{StopHash: a, FilterHeaders: []*chainhash.Hash{&prev}}, bytes.Join([][]byte{base, stop[:], {2}, a[:], b[:]}, nil)},
	} {
		t.Run(tc.in.Command(), func(t *testing.T) {
			encode := func(msg Message) []byte {
				t.Helper()
				var w bytes.Buffer
				require.NoError(t, msg.BtcEncode(&w, ProtocolVersion, BaseEncoding))
				return w.Bytes()
			}
			require.Equal(t, tc.payload, encode(tc.in))
			require.LessOrEqual(t, len(tc.payload), int(tc.in.MaxPayloadLength(ProtocolVersion)))
			before := encode(tc.receiver)
			for pos := range tc.payload {
				err := tc.receiver.BtcDecode(bytes.NewReader(tc.payload[:pos]), ProtocolVersion, BaseEncoding)
				require.Error(t, err, "read at %d", pos)
				require.Equal(t, before, encode(tc.receiver), "receiver changed after %d bytes", pos)
				err = tc.in.BtcEncode(newFixedWriter(pos), ProtocolVersion, BaseEncoding)
				require.ErrorIs(t, err, io.ErrShortWrite, "write at %d", pos)
			}
			stream := bytes.NewReader(append(bytes.Clone(tc.payload), 99))
			require.NoError(t, tc.receiver.BtcDecode(iotest.OneByteReader(stream), ProtocolVersion, BaseEncoding))
			require.Equal(t, 1, stream.Len())
			require.Equal(t, tc.in, tc.receiver)
			if stored, ok := tc.receiver.(interface{ Deserialize(io.Reader) error }); ok {
				require.NoError(t, stored.Deserialize(bytes.NewReader(tc.payload)))
				require.Equal(t, tc.in, tc.receiver)
			}
		})
	}
}

func TestCommittedFilterMissingHash(t *testing.T) {
	h := chainhash.Hash{1}
	headers := NewMsgCFHeaders()
	checkpoint := NewMsgCFCheckpt(0, &h, 2)
	require.NoError(t, headers.AddCFHash(&h))
	require.NoError(t, checkpoint.AddCFHeader(&h))
	require.Error(t, headers.AddCFHash(nil))
	require.Error(t, checkpoint.AddCFHeader(nil))
	require.Len(t, headers.FilterHashes, 1)
	require.Len(t, checkpoint.FilterHeaders, 1)
	headers.FilterHashes = append(headers.FilterHashes, nil)
	checkpoint.FilterHeaders = append(checkpoint.FilterHeaders, nil)
	for _, msg := range []Message{headers, checkpoint} {
		var w bytes.Buffer
		err := msg.BtcEncode(&w, ProtocolVersion, BaseEncoding)
		require.Error(t, err)
		require.Zero(t, w.Len())
		n, err := WriteMessageN(&w, msg, ProtocolVersion, MainNet)
		require.Error(t, err)
		require.Zero(t, n)
		require.Zero(t, w.Len())
	}
}

func TestCommittedFilterCountBoundaries(t *testing.T) {
	stop := chainhash.Hash{2}
	for _, tc := range []struct {
		name  string
		limit int
		empty func() Message
		build func(int) Message
	}{
		{"data", MaxCFilterDataSize, func() Message { return &MsgCFilter{} }, func(n int) Message {
			return NewMsgCFilter(0, &stop, bytes.Repeat([]byte{123}, n))
		}},
		{"headers", MaxCFHeadersPerMsg, func() Message { return &MsgCFHeaders{} }, func(n int) Message {
			return &MsgCFHeaders{StopHash: stop, FilterHashes: filterTestHashes(n)}
		}},
		{"checkpoints", maxCFHeadersLen, func() Message { return &MsgCFCheckpt{} }, func(n int) Message {
			return &MsgCFCheckpt{StopHash: stop, FilterHeaders: filterTestHashes(n)}
		}},
	} {
		counts := []int{0, 1, 252, 253, tc.limit, tc.limit + 1}
		if tc.limit >= 65536 {
			counts = append(counts, 65535, 65536)
		}
		for _, count := range counts {
			t.Run(fmt.Sprintf("%s/%d", tc.name, count), func(t *testing.T) {
				msg := tc.build(count)
				var w bytes.Buffer
				err := msg.BtcEncode(&w, ProtocolVersion, BaseEncoding)
				if count > tc.limit {
					require.Error(t, err)
					require.Empty(t, w.Bytes())
					if tc.name == "headers" {
						w.Write(make([]byte, 65))
					} else {
						w.Write(make([]byte, 33))
					}
					require.NoError(t, WriteVarInt(&w, ProtocolVersion, uint64(count)))
					err = tc.empty().BtcDecode(&w, ProtocolVersion, BaseEncoding)
					if tc.name == "checkpoints" {
						require.ErrorIs(t, err, ErrInsaneCFHeaderCount)
					} else {
						var protocol *MessageError
						require.ErrorAs(t, err, &protocol)
					}
					return
				}
				require.NoError(t, err)
				require.LessOrEqual(t, w.Len(), int(msg.MaxPayloadLength(ProtocolVersion)))
				var original bytes.Buffer
				original.Write(w.Bytes())
				got := tc.empty()
				require.NoError(t, got.BtcDecode(&w, ProtocolVersion, BaseEncoding))
				require.Zero(t, w.Len())
				require.NoError(t, got.BtcEncode(&w, ProtocolVersion, BaseEncoding))
				require.True(t, bytes.Equal(original.Bytes(), w.Bytes()))
			})
		}
	}
	headers := &MsgCFHeaders{FilterHashes: filterTestHashes(MaxCFHeadersPerMsg)}
	require.Error(t, headers.AddCFHash(&stop))
	require.Zero(t, cap(NewMsgCFCheckpt(0, &stop, -1).FilterHeaders))
	require.Equal(t, maxCFHeadersLen, cap(NewMsgCFCheckpt(0, &stop, maxCFHeadersLen+1).FilterHeaders))
	checkpoint := &MsgCFCheckpt{FilterHeaders: make([]*chainhash.Hash, maxCFHeadersLen, maxCFHeadersLen+1)}
	require.Error(t, checkpoint.AddCFHeader(&stop))
}

func filterTestHashes(count int) []*chainhash.Hash {
	hashes := make([]chainhash.Hash, count)
	result := make([]*chainhash.Hash, count)
	for i := range hashes {
		binary.LittleEndian.PutUint32(hashes[i][:], uint32(i))
		result[i] = &hashes[i]
	}
	return result
}
