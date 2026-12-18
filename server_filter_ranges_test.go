// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Verify each response against the filter bytes, including the header
// immediately preceding a range and both sides of the message limits.
func TestServerFilterRanges(t *testing.T) {
	s, h := newResponseServer(t, 2001, true)
	const regular = wire.GCSFilterRegular
	keys := make([]*chainhash.Hash, len(h))
	for i := range h {
		keys[i] = &h[i]
	}
	filters, err := s.cfIndex.FiltersByBlockHashes(keys, regular)
	require.NoError(t, err)
	hashes := make([]chainhash.Hash, len(h))
	headers := make([]chainhash.Hash, len(h)+1)
	for i, data := range filters {
		require.NotEmpty(t, data)
		hashes[i] = chainhash.DoubleHashH(data)
		headers[i+1] = chainhash.DoubleHashH(append(hashes[i][:], headers[i][:]...))
	}

	// Reclaim index values at the end of their DB transaction, before
	// the peer has a chance to serialize the reply.
	db := &responseIndexDB{DB: borrowedDB{s.db}}
	s.cfIndex = indexers.NewCfIndex(db, s.chainParams)
	c := connectResponsePeer(t, s)
	for _, pair := range [][2]int{{0, 0}, {1, 1}, {0, 999}, {1, 1000}, {0, 1000}, {1002, 2001}, {1003, 2001}, {2001, 2000}} {
		start, stop := pair[0], pair[1]
		t.Run(fmt.Sprintf("filters %d-%d", start, stop), func(t *testing.T) {
			got := c.exchange(t, wire.NewMsgGetCFilters(regular, uint32(start), &h[stop]))
			count := stop - start + 1
			if count > wire.MaxGetCFiltersReqRange || count <= 0 {
				require.Empty(t, got)
				return
			}
			require.Equal(t, count, len(got))
			for i, reply := range got {
				m := reply.(*wire.MsgCFilter)
				require.Equal(t, regular, m.FilterType)
				require.Equal(t, h[start+i], m.BlockHash)
				require.Equal(t, filters[start+i], m.Data)
			}
		})
	}
	for _, pair := range [][2]int{{0, 0}, {1, 1}, {0, 1999}, {1, 2000}, {0, 2000}, {1, 2001}, {2, 2001}, {2001, 2001}, {2001, 2000}, {2001, 1999}} {
		start, stop := pair[0], pair[1]
		t.Run(fmt.Sprintf("headers %d-%d", start, stop), func(t *testing.T) {
			got := c.exchange(t, wire.NewMsgGetCFHeaders(regular, uint32(start), &h[stop]))
			count := stop - start + 1
			if count > wire.MaxCFHeadersPerMsg || count <= 0 {
				require.Empty(t, got)
				return
			}
			require.Len(t, got, 1)
			m := got[0].(*wire.MsgCFHeaders)
			require.Equal(t, regular, m.FilterType)
			require.Equal(t, h[stop], m.StopHash)
			require.Equal(t, headers[start], m.PrevFilterHeader)
			require.Len(t, m.FilterHashes, count)
			for i, hash := range m.FilterHashes {
				require.Equal(t, hashes[start+i], *hash)
			}
		})
	}
	t.Run("checkpoints", func(t *testing.T) {
		got := c.exchange(t, wire.NewMsgGetCFCheckpt(regular, &h[2001]))
		require.Len(t, got, 1)
		require.Equal(t, []*chainhash.Hash{&headers[1001], &headers[2001]}, got[0].(*wire.MsgCFCheckpt).FilterHeaders)
	})
	t.Run("out of range", func(t *testing.T) {
		before := db.views.Load()
		var unknown chainhash.Hash
		for _, msg := range []wire.Message{
			wire.NewMsgGetCFilters(regular, math.MaxUint32, &h[1]),
			wire.NewMsgGetCFHeaders(regular, math.MaxInt32+1, &h[1]),
			wire.NewMsgGetCFHeaders(regular, math.MaxUint32, &h[1]),
			wire.NewMsgGetCFilters(regular, 0, &unknown),
			wire.NewMsgGetCFHeaders(regular, 0, &unknown),
			wire.NewMsgGetCFCheckpt(regular, &unknown),
			wire.NewMsgGetCFilters(1, 0, &h[1]),
			wire.NewMsgGetCFHeaders(1, 0, &h[1]),
			wire.NewMsgGetCFCheckpt(1, &h[1]),
		} {
			require.Empty(t, c.exchange(t, msg))
		}
		require.Equal(t, before, db.views.Load())
	})
	t.Run("database unavailable", func(t *testing.T) {
		db.fail.Store(true)
		defer db.fail.Store(false)
		for _, msg := range []wire.Message{
			wire.NewMsgGetCFilters(regular, 0, &h[3]),
			wire.NewMsgGetCFHeaders(regular, 0, &h[3]),
			wire.NewMsgGetCFHeaders(regular, 1, &h[3]),
		} {
			require.Empty(t, c.exchange(t, msg))
		}
	})
	t.Run("block header locators", func(t *testing.T) {
		for _, tc := range []struct {
			locators           []int
			stop, first, count int
		}{
			{nil, 1, 1, 1}, {[]int{0}, 2001, 1, 2000}, {[]int{0}, 2000, 1, 2000},
			{[]int{1}, 2001, 2, 2000}, {[]int{2}, 2001, 3, 1999}, {[]int{2001}, 2001, 0, 0},
			{[]int{-1}, 3, 1, 3}, {[]int{-1, 1}, 3, 2, 2},
		} {
			msg := wire.NewMsgGetHeaders()
			msg.HashStop = h[tc.stop]
			for _, i := range tc.locators {
				var hash chainhash.Hash
				if i >= 0 {
					hash = h[i]
				}
				require.NoError(t, msg.AddBlockLocatorHash(&hash))
			}
			got := c.exchange(t, msg)
			require.Len(t, got, 1)
			headers := got[0].(*wire.MsgHeaders).Headers
			require.Equal(t, tc.count, len(headers))
			for i, header := range headers {
				require.Equal(t, h[tc.first+i], header.BlockHash())
				require.Equal(t, h[tc.first+i-1], header.PrevBlock)
			}
		}
	})
}

func TestServerFilterAvailability(t *testing.T) {
	for _, tc := range []struct {
		name    string
		height  int
		enabled bool
	}{
		{"index disabled", 3, false}, {"still syncing", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, h := newResponseServer(t, tc.height, tc.enabled)
			c := connectResponsePeer(t, s)
			stop := &h[tc.height]
			for _, msg := range []wire.Message{
				wire.NewMsgGetCFilters(wire.GCSFilterRegular, 0, stop),
				wire.NewMsgGetCFHeaders(wire.GCSFilterRegular, 0, stop),
				wire.NewMsgGetCFCheckpt(wire.GCSFilterRegular, stop),
			} {
				require.Empty(t, c.exchange(t, msg))
			}
			query := wire.NewMsgGetHeaders()
			query.HashStop = *stop
			replies := c.exchange(t, query)
			if tc.height == 0 {
				require.Empty(t, replies)
			} else {
				require.Len(t, replies, 1)
				require.Equal(t, *stop, replies[0].(*wire.MsgHeaders).Headers[0].BlockHash())
			}
		})
	}
}

type delayedFilterReads struct {
	database.DB
	started, release chan struct{}
	mu               sync.Mutex
	calls            int
}

func (d *delayedFilterReads) View(fn func(database.Tx) error) error {
	d.mu.Lock()
	d.calls++
	first := d.calls == 1
	d.mu.Unlock()
	if first {
		close(d.started)
		<-d.release
	}
	return d.DB.View(fn)
}

// A shorter lookup starting first may complete last. The DB call should
// hold no cache lock and cannot evict the longer matching snapshot.
func TestServerConcurrentCheckpoints(t *testing.T) {
	s, h := newResponseServer(t, 3, true)
	db := &delayedFilterReads{DB: s.db, started: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(db.release) })
	defer release()
	s.cfIndex = indexers.NewCfIndex(db, s.chainParams)
	type result struct {
		entries []cfHeaderKV
		err     error
	}
	fetch := func(n int) <-chan result {
		output := make(chan result, 1)
		go func() {
			entries, err := s.filterCheckpoints(wire.GCSFilterRegular, h[:n])
			output <- result{entries, err}
		}()
		return output
	}
	take := func(ch <-chan result) []cfHeaderKV {
		t.Helper()
		select {
		case got := <-ch:
			require.NoError(t, got.err)
			return got.entries
		case <-time.After(5 * time.Second):
			t.Fatal("cache update did not finish")
		}
		return nil
	}
	short := fetch(2)
	select {
	case <-db.started:
	case <-time.After(5 * time.Second):
		t.Fatal("no database lookup")
	}
	full := take(fetch(4))
	release()
	require.Len(t, full, 4)
	require.Equal(t, full[:2], take(short))
	require.Equal(t, full, take(fetch(4)))
	require.Equal(t, 2, db.calls)
}
