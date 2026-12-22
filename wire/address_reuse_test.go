// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package wire

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A decoder that receives only part of the next message must not
// publish any of its entries over a previously completed result.
func TestAddressDecodeReuse(t *testing.T) {
	first := NetAddressV2FromBytes(time.Unix(1, 0), SFNodeNetwork, net.ParseIP("192.0.2.1"), 8333)
	second := NetAddressV2FromBytes(time.Unix(2, 0), 0, net.ParseIP("2001:db8::1"), 18444)
	prev := NetAddressV2FromBytes(time.Unix(3, 0), 0, net.ParseIP("192.0.2.9"), 5555)
	// Legacy addr always decodes into a 16-byte IP.
	firstLegacy := first.ToLegacy()
	firstLegacy.IP = firstLegacy.IP.To16()
	for _, tc := range []struct {
		dst, original, next Message
	}{
		{
			dst:      &MsgAddr{[]*NetAddress{prev.ToLegacy()}},
			original: &MsgAddr{[]*NetAddress{prev.ToLegacy()}},
			next:     &MsgAddr{[]*NetAddress{firstLegacy, second.ToLegacy()}},
		},
		{
			dst:      &MsgAddrV2{[]*NetAddressV2{prev}},
			original: &MsgAddrV2{[]*NetAddressV2{prev}},
			next:     &MsgAddrV2{[]*NetAddressV2{first, second}},
		},
	} {
		t.Run(tc.dst.Command(), func(t *testing.T) {
			var buf bytes.Buffer
			require.NoError(t, tc.next.BtcEncode(&buf, ProtocolVersion, BaseEncoding))
			for end := 0; end < buf.Len(); end++ {
				r := bytes.NewReader(buf.Bytes()[:end])
				require.Error(t, tc.dst.BtcDecode(r, ProtocolVersion, BaseEncoding), "cut at %d", end)
				require.Equal(t, tc.original, tc.dst, "cut at %d", end)
			}
			require.NoError(t, tc.dst.BtcDecode(&buf, ProtocolVersion, BaseEncoding))
			require.Equal(t, tc.next, tc.dst)
			require.Empty(t, buf.Bytes())
			require.NoError(t, tc.dst.BtcDecode(bytes.NewReader([]byte{0}), ProtocolVersion, BaseEncoding))
			require.NoError(t, tc.dst.BtcEncode(&buf, ProtocolVersion, BaseEncoding))
			require.Equal(t, []byte{0}, buf.Bytes())
		})
	}
}

func TestSkipUnknownAddressAndContinue(t *testing.T) {
	data := []byte{
		3,
		1, 0, 0, 0, 1, 1, 4, 192, 0, 2, 1, 0x20, 0x8d,
		2, 0, 0, 0, 0, 0xff, 2, 42, 99, 0, 1,
		3, 0, 0, 0, 1, 1, 4, 192, 0, 2, 2, 0x20, 0x8e,
	}
	var msg MsgAddrV2
	r := bytes.NewReader(data)
	require.NoError(t, msg.BtcDecode(r, ProtocolVersion, BaseEncoding))
	require.Zero(t, r.Len())
	require.Len(t, msg.AddrList, 2)
	require.Equal(t, "192.0.2.1", msg.AddrList[0].Addr.String())
	require.Equal(t, "192.0.2.2", msg.AddrList[1].Addr.String())
	require.Equal(t, uint16(8334), msg.AddrList[1].Port)
}
