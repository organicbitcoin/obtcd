// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package addrmgr

import (
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestAddressResolver(t *testing.T) {
	failure := errors.New("lookup failed")
	for _, tc := range []struct {
		name string
		ips  []net.IP
		err  error
		want string
	}{
		{"lookup error", nil, failure, ""},
		{"empty", nil, nil, ""},
		{"nil IP", []net.IP{nil}, nil, ""},
		{"wrong length", []net.IP{make(net.IP, 10)}, nil, ""},
		{"multiple", []net.IP{net.IPv4(8, 8, 8, 8), net.ParseIP("2001:470::1")}, nil, "8.8.8.8:1234"},
		{"skip invalid", []net.IP{nil, net.ParseIP("2001:470::1")}, nil, "[2001:470::1]:1234"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := New(t.TempDir(), func(host string) ([]net.IP, error) {
				require.Equal(t, "peer.test", host)
				return tc.ips, tc.err
			})
			addr, err := a.DeserializeNetAddress("peer.test:1234", wire.SFNodeWitness)
			if tc.want == "" {
				require.Error(t, err)
				require.Nil(t, addr)
				if tc.err != nil {
					require.ErrorIs(t, err, tc.err)
				}
				return
			}
			require.NoError(t, err)
			require.NotNil(t, addr.Addr)
			require.Equal(t, tc.want, NetAddressKey(addr))
			require.Equal(t, wire.SFNodeWitness, addr.Services)
		})
	}

	a := New(t.TempDir(), nil)
	for _, bad := range []string{"no-port", "8.8.8.8:65536", "[2001:470::1]:x", "peer.test:1234", ":1234"} {
		_, err := a.DeserializeNetAddress(bad, 0)
		require.Error(t, err, bad)
	}
}

func TestAddressLiteral(t *testing.T) {
	a := New(t.TempDir(), func(string) ([]net.IP, error) {
		t.Fatal("literal address sent to resolver")
		return nil, nil
	})
	for _, size := range []int{4, 16, 10, wire.TorV3Size} {
		data := make([]byte, size)
		for i := range data {
			data[i] = byte(i + 1)
		}
		addr := wire.NetAddressV2FromBytes(time.Now(), wire.SFNodeWitness, data, 65535)
		key := NetAddressKey(addr)
		for _, raw := range []string{key, strings.ToUpper(key)} {
			decoded, err := a.DeserializeNetAddress(raw, addr.Services)
			require.NoError(t, err, raw)
			require.Equal(t, key, NetAddressKey(decoded))
			require.Equal(t, addr.Services, decoded.Services)
			require.Equal(t, addr.IsTorV3(), decoded.IsTorV3())
		}
	}
}

func TestAddressOnionErrors(t *testing.T) {
	v3 := wire.NetAddressV2FromBytes(time.Now(), 0, make([]byte, wire.TorV3Size), 8333)
	name := v3.Addr.String()
	for _, tc := range []struct{ name, host string }{
		{"short", "short.onion"},
		{"v2 alphabet", strings.Repeat("!", 16) + ".onion"},
		{"v2 padding", strings.Repeat("a", 8) + "aaaaaa==.onion"},
		{"v3 alphabet", strings.Repeat("!", 56) + ".onion"},
		{"v3 checksum", "b" + name[1:]},
		{"v3 version", name[:55] + "a.onion"},
		{"v3 padding", name[:48] + "aa======.onion"},
		{"v3 newline", name[:55] + "\n.onion"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			a := New(t.TempDir(), func(string) ([]net.IP, error) {
				called = true
				return nil, errors.New("unexpected lookup")
			})
			addr, err := a.HostToNetAddress(tc.host, 8333, 0)
			require.False(t, called)
			require.Error(t, err)
			require.Nil(t, addr)
		})
	}
}
