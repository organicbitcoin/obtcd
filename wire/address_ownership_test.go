// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package wire

import (
	"bytes"
	"net"
	"testing"
	"time"
)

func TestLegacyAddressOwnsIP(t *testing.T) {
	for _, tc := range []struct {
		name string
		addr []byte
	}{
		{"ipv4", net.IPv4(192, 0, 2, 1).To4()},
		{"ipv6", net.ParseIP("2001:db8::1")},
		{"torv2", make([]byte, torv2Size)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := NetAddressV2FromBytes(time.Unix(1, 0), SFNodeNetwork, tc.addr, 18555)
			name := src.Addr.String()
			legacy := src.ToLegacy()
			want := bytes.Clone(legacy.IP)
			legacy.IP[0]++
			legacy.Port++
			legacy.Services = 0

			again := src.ToLegacy()
			if src.Addr.String() != name || !bytes.Equal(again.IP, want) ||
				again.Services != SFNodeNetwork || again.Port != 18555 ||
				!again.Timestamp.Equal(src.Timestamp) {
				t.Fatalf("editing a legacy copy changed the v2 address %s", name)
			}
		})
	}
}
