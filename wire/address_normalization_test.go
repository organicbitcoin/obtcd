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

// net.ParseIP, net.IPv4 and a DNS resolver can describe one endpoint
// with either four bytes or a mapped IPv6 slice. Both should relay the
// same IPv4 network ID, size, address and port.
func TestIPv4AddressRepresentations(t *testing.T) {
	want := []byte{1, 2, 0, 0, 0, 1, 1, 4, 192, 0, 2, 1, 0x20, 0x8d}
	check := func(t *testing.T, addr *NetAddressV2) {
		t.Helper()
		msg := &MsgAddrV2{AddrList: []*NetAddressV2{addr}}
		var encoded bytes.Buffer
		require.NoError(t, msg.BtcEncode(&encoded, AddrV2Version, BaseEncoding))
		require.Equal(t, want, encoded.Bytes())
		require.Equal(t, string(ipv4), addr.Addr.Network())
		require.Equal(t, "192.0.2.1", addr.Addr.String())
		require.True(t, addr.ToLegacy().IP.Equal(net.IPv4(192, 0, 2, 1)))
	}
	for name, ip := range map[string]net.IP{
		"four bytes": {192, 0, 2, 1},
		"ParseIP":    net.ParseIP("192.0.2.1"),
		"IPv4":       net.IPv4(192, 0, 2, 1),
		"mapped":     net.ParseIP("::ffff:192.0.2.1"),
	} {
		t.Run(name, func(t *testing.T) {
			addr := NetAddressV2FromBytes(time.Unix(2, 0), SFNodeNetwork, ip, 8333)
			clear(ip)
			check(t, addr)
		})
	}
	t.Run("previous encoding", func(t *testing.T) {
		encoded := []byte{1, 2, 0, 0, 0, 1, 2, 16}
		encoded = append(encoded, net.ParseIP("192.0.2.1")...)
		encoded = append(encoded, 0x20, 0x8d)
		var msg MsgAddrV2
		reader := bytes.NewReader(encoded)
		require.NoError(t, msg.BtcDecode(reader, AddrV2Version, BaseEncoding))
		require.Zero(t, reader.Len())
		require.Len(t, msg.AddrList, 1)
		check(t, msg.AddrList[0])
	})
	t.Run("native IPv6", func(t *testing.T) {
		for _, host := range []string{"::c000:201", "2001:db8::1", "64:ff9b::c000:201"} {
			ip := net.ParseIP(host)
			addr := NetAddressV2FromBytes(time.Unix(2, 0), SFNodeNetwork, ip, 8333)
			require.Equal(t, string(ipv6), addr.Addr.Network())
			require.Equal(t, ip, addr.ToLegacy().IP)
		}
	})
}
