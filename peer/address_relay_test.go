// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package peer

import (
	"fmt"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func relayCandidates(n int) ([]*wire.NetAddress, []*wire.NetAddressV2) {
	v1 := make([]*wire.NetAddress, n)
	v2 := make([]*wire.NetAddressV2, n)
	for i := range n {
		ip := net.IPv4(192, 0, byte(i>>8), byte(i)).To4()
		port := uint16(i + 1)
		v1[i] = wire.NewNetAddressIPPort(ip, port, 0)
		v2[i] = wire.NetAddressV2FromBytes(time.Unix(1, 0), 0, ip, port)
	}
	return v1, v2
}

// Using the port as a unique label keeps failures readable even for
// a full message. Every returned entry must come from a different input.
func checkSample(t *testing.T, ports []uint16, count, limit int) {
	t.Helper()
	require.Len(t, ports, min(count, limit))
	seen := make(map[uint16]bool, len(ports))
	for i, port := range ports {
		if port == 0 || int(port) > count || seen[port] {
			t.Fatalf("entry %d duplicated or outside the input: port %d", i, port)
		}
		if count <= limit && int(port) != i+1 {
			t.Fatalf("reordered entry %d below the message limit", i)
		}
		seen[port] = true
	}
}

func TestPushAddrSample(t *testing.T) {
	const limit = wire.MaxAddrPerMsg
	for _, n := range []int{0, 1, limit - 1, limit, limit + 1, 2*limit + 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			p := inventoryPeer()
			src, _ := relayCandidates(n)
			before := slices.Clone(src)
			got, err := p.PushAddrMsg(src)
			require.NoError(t, err)
			require.True(t, slices.Equal(before, src))
			ports := make([]uint16, len(got))
			for i, addr := range got {
				ports[i] = addr.Port
			}
			checkSample(t, ports, n, limit)
			if n == 0 {
				require.Empty(t, p.outputQueue)
				return
			}
			require.Len(t, p.outputQueue, 1)
			msg := (<-p.outputQueue).msg.(*wire.MsgAddr)
			require.Equal(t, got, msg.AddrList)
		})
	}
}

func TestPushAddrV2Sample(t *testing.T) {
	const limit = wire.MaxV2AddrPerMsg
	for _, n := range []int{0, 1, limit - 1, limit, limit + 1, 2*limit + 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			p := inventoryPeer()
			_, src := relayCandidates(n)
			before := slices.Clone(src)
			got, err := p.PushAddrV2Msg(src)
			require.NoError(t, err)
			require.True(t, slices.Equal(before, src))
			ports := make([]uint16, len(got))
			for i, addr := range got {
				ports[i] = addr.Port
			}
			checkSample(t, ports, n, limit)
			if n == 0 {
				require.Empty(t, p.outputQueue)
				return
			}
			require.Len(t, p.outputQueue, 1)
			msg := (<-p.outputQueue).msg.(*wire.MsgAddrV2)
			require.Equal(t, got, msg.AddrList)
		})
	}
}
