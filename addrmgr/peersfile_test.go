// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package addrmgr

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"testing"
	"testing/iotest"
	"time"

	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Use the original on-disk field types, including a numeric array for the
// key and short bucket lists such as those written by early v1 nodes.
type peerFileFixture struct {
	Version      int
	Key          [32]byte
	Addresses    []*serializedKnownAddress
	NewBuckets   [][]string
	TriedBuckets [][]string
}

func peerFixture() *peerFileFixture {
	const source = "[2001:470::1]:8333"
	const recent = 1700000000
	return &peerFileFixture{
		Version: 2,
		Key:     [32]byte{0: 7, 31: 255},
		Addresses: []*serializedKnownAddress{
			{Addr: "8.8.8.8:1234", Src: source, Attempts: 3, TimeStamp: recent - 60,
				LastAttempt: recent - 1, LastSuccess: time.Time{}.Unix(), Services: wire.SFNodeWitness},
			{Addr: "8.8.4.4:8333", Src: source, TimeStamp: recent, LastAttempt: recent,
				LastSuccess: recent, SrcServices: wire.SFNodeBloom},
		},
		NewBuckets:   [][]string{{"8.8.8.8:1234"}, nil, {"8.8.8.8:1234"}},
		TriedBuckets: [][]string{nil, {"8.8.4.4:8333"}},
	}
}

func writeFixture(t *testing.T, a *AddrManager, f *peerFileFixture) []byte {
	t.Helper()
	data, err := json.Marshal(f)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(a.peersFile, data, 0600))
	return data
}

func checkPeerState(t *testing.T, a *AddrManager, f *peerFileFixture) {
	t.Helper()
	require.Equal(t, f.Key, a.key)
	require.Equal(t, 1, a.nNew)
	require.Equal(t, 1, a.nTried)
	require.Len(t, a.addrIndex, 2)
	for i, rec := range f.Addresses {
		ka := a.addrIndex[rec.Addr]
		require.NotNil(t, ka)
		require.Equal(t, rec.TimeStamp, ka.na.Timestamp.Unix())
		require.Equal(t, rec.Src, NetAddressKey(ka.srcAddr))
		require.Equal(t, rec.LastAttempt, ka.LastAttempt().Unix())
		require.Equal(t, rec.LastSuccess, ka.lastsuccess.Unix())
		require.Equal(t, rec.Attempts, ka.attempts)
		services, srcServices := rec.Services, rec.SrcServices
		if f.Version == 1 {
			services, srcServices = wire.SFNodeNetwork, wire.SFNodeNetwork
		}
		require.Equal(t, services, ka.Services())
		require.Equal(t, srcServices, ka.srcAddr.Services)
		if i == 0 {
			require.False(t, ka.tried)
			require.Equal(t, 2, ka.refs)
			require.Same(t, ka, a.addrNew[0][rec.Addr])
			require.Same(t, ka, a.addrNew[2][rec.Addr])
			require.True(t, ka.lastsuccess.IsZero())
		} else {
			require.True(t, ka.tried)
			require.Zero(t, ka.refs)
			require.Same(t, ka, a.addrTried[1].Front().Value)
		}
	}
}

func TestPeerSnapshotRoundTrip(t *testing.T) {
	for _, v := range []int{1, 2} {
		t.Run(fmt.Sprintf("v%d", v), func(t *testing.T) {
			dir := t.TempDir()
			a := New(dir, nil)
			f := peerFixture()
			f.Version = v
			writeFixture(t, a, f)
			require.NoError(t, a.loadPeers())
			checkPeerState(t, a, f)
			require.NoError(t, a.savePeers())
			data, err := os.ReadFile(a.peersFile)
			require.NoError(t, err)
			var disk peerFileFixture
			require.NoError(t, json.Unmarshal(data, &disk))
			require.Equal(t, serialisationVersion, disk.Version)
			require.Equal(t, f.Key, disk.Key)
			require.Len(t, disk.NewBuckets, newBucketCount)
			require.Len(t, disk.TriedBuckets, triedBucketCount)
			b := New(dir, nil)
			require.NoError(t, b.loadPeers())
			require.NoError(t, b.loadPeers())
			checkPeerState(t, b, f)
			b.Good(b.addrIndex[f.Addresses[0].Addr].NetAddress())
			require.Empty(t, b.addrNew[0])
			require.Empty(t, b.addrNew[2])
			require.Equal(t, 2, b.nTried)
			require.Zero(t, b.nNew)
		})
	}
}

func TestPeerSnapshotFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modify func(*peerFileFixture)
	}{
		{"zero version", func(f *peerFileFixture) { f.Version = 0 }},
		{"future version", func(f *peerFileFixture) { f.Version++ }},
		{"negative attempts", func(f *peerFileFixture) { f.Addresses[0].Attempts = -1 }},
		{"invalid port", func(f *peerFileFixture) { f.Addresses[0].Addr = "8.8.8.8:65536" }},
		{"invalid source", func(f *peerFileFixture) { f.Addresses[0].Src = "invalid" }},
		{"name in file", func(f *peerFileFixture) { f.Addresses[0].Src = "peer.test:8333" }},
		{"duplicate entry", func(f *peerFileFixture) { f.Addresses = append(f.Addresses, f.Addresses[0]) }},
		{"unknown new", func(f *peerFileFixture) { f.NewBuckets[1] = []string{"missing"} }},
		{"unknown tried", func(f *peerFileFixture) { f.TriedBuckets = append(f.TriedBuckets, []string{"missing"}) }},
		{"duplicate in bucket", func(f *peerFileFixture) { f.NewBuckets[0] = append(f.NewBuckets[0], f.Addresses[0].Addr) }},
		{"too many references", func(f *peerFileFixture) {
			for i := 2; i <= newBucketsPerAddress; i++ {
				f.NewBuckets = append(f.NewBuckets, f.NewBuckets[0])
			}
		}},
		{"extra new bucket", func(f *peerFileFixture) {
			f.NewBuckets = append(f.NewBuckets, make([][]string, newBucketCount+1-len(f.NewBuckets))...)
			f.NewBuckets[newBucketCount] = f.NewBuckets[0]
		}},
		{"extra tried bucket", func(f *peerFileFixture) {
			f.TriedBuckets = append(f.TriedBuckets, make([][]string, triedBucketCount+1-len(f.TriedBuckets))...)
			f.TriedBuckets[triedBucketCount] = f.TriedBuckets[1]
		}},
		{"duplicate tried", func(f *peerFileFixture) { f.TriedBuckets[0] = f.TriedBuckets[1] }},
		{"orphan", func(f *peerFileFixture) { f.NewBuckets = nil }},
		{"both sets", func(f *peerFileFixture) { f.TriedBuckets[0] = f.NewBuckets[0] }},
		{"null record", func(f *peerFileFixture) { f.Addresses[0] = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookedUp := false
			a := New(t.TempDir(), func(string) ([]net.IP, error) {
				lookedUp = true
				return []net.IP{net.IPv4(8, 8, 8, 8)}, nil
			})
			f := peerFixture()
			tc.modify(f)
			data := writeFixture(t, a, f)
			addr := bucketAddress(44, time.Now())
			a.AddAddress(addr, addr)
			a.Good(addr)
			original, key := a.find(addr), a.key
			require.Error(t, a.loadPeers())
			require.False(t, lookedUp)
			require.Equal(t, 1, a.NumAddresses())
			require.Equal(t, 1, a.nTried)
			require.Zero(t, a.nNew)
			require.Same(t, original, a.find(addr))
			require.Equal(t, key, a.key)
			require.Error(t, a.savePeers())
			after, err := os.ReadFile(a.peersFile)
			require.NoError(t, err)
			require.Equal(t, data, after)
			// Once the operator restores a valid file a new load can
			// replace the old state and enable persistence again.
			clean := peerFixture()
			writeFixture(t, a, clean)
			require.NoError(t, a.loadPeers())
			checkPeerState(t, a, clean)
			rec := clean.Addresses[0]
			rec.Services = wire.SFNodeBloom
			a.SetServices(a.addrIndex[rec.Addr].NetAddress(), rec.Services)
			require.NoError(t, a.savePeers())
			fresh := New("", nil)
			fresh.peersFile = a.peersFile
			require.NoError(t, fresh.loadPeers())
			checkPeerState(t, fresh, clean)
		})
	}
}

func TestPeerSnapshotMalformed(t *testing.T) {
	for _, data := range []string{"", "{", "null", `{"Version":2}`, `{"Version":2,"Key":[1,2]}`, `{"Version":2,"Key":[999,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0]}`} {
		t.Run(data, func(t *testing.T) {
			a := New(t.TempDir(), nil)
			require.NoError(t, os.WriteFile(a.peersFile, []byte(data), 0600))
			require.Error(t, a.loadPeers())
			require.Zero(t, a.NumAddresses())
			require.Error(t, a.savePeers())
			after, err := os.ReadFile(a.peersFile)
			require.NoError(t, err)
			require.Equal(t, data, string(after))
		})
	}
	t.Run("second document", func(t *testing.T) {
		a := New(t.TempDir(), nil)
		data := writeFixture(t, a, peerFixture())
		data = append(data, []byte("\n{}")...)
		require.NoError(t, os.WriteFile(a.peersFile, data, 0600))
		require.ErrorContains(t, a.loadPeers(), "unexpected data after peer snapshot")
		require.Zero(t, a.NumAddresses())
		require.Error(t, a.savePeers())
		after, err := os.ReadFile(a.peersFile)
		require.NoError(t, err)
		require.Equal(t, data, after)
	})
}

func TestPeerSnapshotBucketCapacity(t *testing.T) {
	for _, tc := range []struct {
		name       string
		tried      bool
		size, want int
	}{
		{"exact", false, newBucketSize, newBucketSize},
		{"old off by one", false, newBucketSize + 1, newBucketSize},
		{"overfull", false, newBucketSize + 2, 0},
		{"tried exact", true, triedBucketSize, triedBucketSize},
		{"tried overfull", true, triedBucketSize + 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := New(t.TempDir(), nil)
			f := &peerFileFixture{Version: 2}
			keys := make([]string, tc.size)
			now := time.Now().Unix()
			for i := range keys {
				keys[i] = NetAddressKey(bucketAddress(i, time.Now()))
				f.Addresses = append(f.Addresses, &serializedKnownAddress{
					Addr: keys[i], Src: keys[i], TimeStamp: now - int64(tc.size-i),
				})
			}
			if tc.tried {
				f.TriedBuckets = [][]string{keys}
			} else {
				f.NewBuckets = [][]string{keys}
			}
			data := writeFixture(t, a, f)
			err := a.loadPeers()
			if tc.want == 0 {
				require.ErrorContains(t, err, "oversized")
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, a.NumAddresses())
			require.Equal(t, tc.want, len(a.addrIndex))
			if tc.want == 0 {
				require.Error(t, a.savePeers())
				after, err := os.ReadFile(a.peersFile)
				require.NoError(t, err)
				require.Equal(t, data, after)
			} else if tc.tried {
				require.Equal(t, tc.want, a.addrTried[0].Len())
			} else {
				require.Equal(t, tc.want, len(a.addrNew[0]))
				require.Equal(t, tc.want == tc.size, a.addrIndex[keys[0]] != nil)
			}
		})
	}
}

// A failed reload must leave both the old in-memory index and the exact
// unreadable on-disk snapshot available to the operator.
func TestPeerSnapshotTrailingError(t *testing.T) {
	a := New(t.TempDir(), nil)
	original := peerFixture()
	writeFixture(t, a, original)
	require.NoError(t, a.loadPeers())
	replacement := peerFixture()
	replacement.Key[0]++
	data := append(writeFixture(t, a, replacement), []byte("\n?")...)
	require.NoError(t, os.WriteFile(a.peersFile, data, 0600))
	err := a.loadPeers()
	var syntax *json.SyntaxError
	require.ErrorAs(t, err, &syntax)
	require.Equal(t, int64(len(data)), syntax.Offset)
	checkPeerState(t, a, original)
	require.ErrorIs(t, a.savePeers(), syntax)
	after, err := os.ReadFile(a.peersFile)
	require.NoError(t, err)
	require.Equal(t, data, after)

	writeFixture(t, a, replacement)
	require.NoError(t, a.loadPeers())
	checkPeerState(t, a, replacement)
	require.NoError(t, a.savePeers())
}

type peerFileReader struct {
	io.Reader
	closes int
	err    error
}

func (r *peerFileReader) Close() error {
	r.closes++
	return r.err
}

func TestPeerSnapshotIOErrors(t *testing.T) {
	data, err := json.Marshal(peerFixture())
	require.NoError(t, err)
	readErr := errors.New("incomplete peer file read")
	closeErr := errors.New("peer file close failed")
	for _, test := range []struct {
		name      string
		reader    io.Reader
		wantRead  bool
		wantClose bool
	}{
		{"complete", bytes.NewReader(append(data, '\n')), false, false},
		{"read failure", iotest.ErrReader(readErr), true, false},
		{"after record", io.MultiReader(bytes.NewReader(data), iotest.ErrReader(readErr)), true, false},
		{"close failure", bytes.NewReader(data), false, true},
		{"both failures", iotest.ErrReader(readErr), true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := &peerFileReader{Reader: test.reader}
			if test.wantClose {
				r.err = closeErr
			}
			result, err := readPeerSnapshot(r)
			require.Equal(t, 1, r.closes)
			require.Equal(t, test.wantRead, errors.Is(err, readErr))
			require.Equal(t, test.wantClose, errors.Is(err, closeErr))
			if test.wantRead || test.wantClose {
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, peerFixture().Addresses, result.Addresses)
		})
	}
}
